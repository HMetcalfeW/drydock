package mockllm

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	sessionHeader = "X-Amz-Security-Token"
	dateHeader    = "X-Amz-Date"

	sigV4Algorithm  = "AWS4-HMAC-SHA256"
	sigV4Terminator = "aws4_request"
	sigV4TimeFormat = "20060102T150405Z"
	sigV4Skew       = 5 * time.Minute
	// bedrockSigningName is the service bedrock-runtime requires in the credential scope.
	bedrockSigningName = "bedrock"

	// syntheticKeyPrefix starts every access key ID the mock knows. AWS issues none that start this way, so a
	// real credential is refused here like any key AWS has no record of.
	syntheticKeyPrefix = "E2E"
	// syntheticScheme keys the derivations below. It is public on purpose: these credentials open nothing but
	// this mock, which can recompute a signature from the access key ID alone and so holds no Secret.
	syntheticScheme = "drydock mock bedrock credential v1"
)

var sigV4Auth = regexp.MustCompile(
	`^` + sigV4Algorithm + ` Credential=([^/,\s]+)/(\d{8})/([a-z0-9-]+)/([a-z0-9-]+)/` + sigV4Terminator + `,\s*` +
		`SignedHeaders=([a-z0-9_;-]+),\s*Signature=([0-9a-f]{64})$`)

// BedrockSession says what a synthetic credential allows, as an assumed role's session does.
type BedrockSession struct {
	// Expires is when the mock starts to refuse the session token.
	Expires time.Time
	// Models holds the upstream model IDs the session may invoke. Empty allows every model.
	Models []string
}

// BedrockCredentials is an AWS-shaped session credential that only this mock accepts.
type BedrockCredentials struct {
	AccessKeyID, SecretKey, SessionToken string
}

// IssueBedrockCredentials returns a new synthetic credential for the session. The session travels inside the
// token, so any mock process can check it.
func IssueBedrockCredentials(session BedrockSession) (BedrockCredentials, error) {
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return BedrockCredentials{}, fmt.Errorf("read random bytes: %w", err)
	}
	accessKeyID := syntheticKeyPrefix + strings.ToUpper(hex.EncodeToString(id))
	claims, err := json.Marshal(sessionClaims{Expires: session.Expires.Unix(), Models: session.Models})
	if err != nil {
		return BedrockCredentials{}, fmt.Errorf("marshal session: %w", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(claims)
	return BedrockCredentials{
		AccessKeyID:  accessKeyID,
		SecretKey:    syntheticSecret(accessKeyID),
		SessionToken: payload + "." + sessionMAC(accessKeyID, payload),
	}, nil
}

type sessionClaims struct {
	Expires int64    `json:"exp"`
	Models  []string `json:"models,omitempty"`
}

func (c sessionClaims) allows(model string) bool {
	return len(c.Models) == 0 || slices.Contains(c.Models, model)
}

func syntheticSecret(accessKeyID string) string {
	// 40 characters, the length of an AWS secret access key.
	return hex.EncodeToString(hmacSHA256([]byte(syntheticScheme), "secret:"+accessKeyID))[:40]
}

func sessionMAC(accessKeyID, payload string) string {
	return hex.EncodeToString(hmacSHA256([]byte(syntheticScheme), "session:"+accessKeyID+":"+payload))
}

// readSession returns the claims of a token issued with this access key ID, and false for any other.
func readSession(accessKeyID, token string) (sessionClaims, bool) {
	payload, mac, found := strings.Cut(token, ".")
	if !found || !strings.HasPrefix(accessKeyID, syntheticKeyPrefix) ||
		!hmac.Equal([]byte(mac), []byte(sessionMAC(accessKeyID, payload))) {
		return sessionClaims{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return sessionClaims{}, false
	}
	var claims sessionClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return sessionClaims{}, false
	}
	return claims, true
}

// awsError is a refusal in the shape AWS's front end uses: the type in a header, the message in the body.
type awsError struct {
	status  int
	errType string
	message string
}

func (e *awsError) Error() string { return e.errType + ": " + e.message }

func forbidden(errType, message string) *awsError {
	return &awsError{status: http.StatusForbidden, errType: errType, message: message}
}

// invalidSignature refuses a known, unexpired credential whose scope, date or signature is wrong.
func invalidSignature(message string) *awsError {
	return forbidden("InvalidSignatureException", message)
}

func writeAWSError(w http.ResponseWriter, e *awsError) {
	w.Header().Set("X-Amzn-ErrorType", e.errType)
	w.Header().Set("X-Amzn-RequestId", "00000000-0000-4000-8000-000000000000")
	writeJSON(w, e.status, map[string]any{"message": e.message})
}

type sigV4Scope struct {
	Date        string
	Region      string
	Service     string
	AccessKeyID string
}

func (s sigV4Scope) String() string {
	return strings.Join([]string{s.Date, s.Region, s.Service, sigV4Terminator}, "/")
}

type sigV4Header struct {
	scope         sigV4Scope
	signedHeaders []string
	signature     string
}

var (
	errSigV4Missing   = errors.New("missing")
	errSigV4Malformed = errors.New("malformed")
)

func parseSigV4(header string) (sigV4Header, error) {
	if strings.TrimSpace(header) == "" {
		return sigV4Header{}, errSigV4Missing
	}
	m := sigV4Auth.FindStringSubmatch(header)
	if m == nil {
		return sigV4Header{}, errSigV4Malformed
	}
	return sigV4Header{
		scope:         sigV4Scope{AccessKeyID: m[1], Date: m[2], Region: m[3], Service: m[4]},
		signedHeaders: strings.Split(m[5], ";"),
		signature:     m[6],
	}, nil
}

// readAuthorization is the part of the check that needs no body.
func readAuthorization(r *http.Request) (sigV4Header, *awsError) {
	auth, err := parseSigV4(r.Header.Get("Authorization"))
	switch {
	case errors.Is(err, errSigV4Missing):
		return sigV4Header{}, forbidden("MissingAuthenticationToken", "Missing Authentication Token")
	case err != nil:
		return sigV4Header{}, forbidden("IncompleteSignature",
			"Authorization header requires 'Credential', 'SignedHeaders' and 'Signature' parameters in the AWS4-HMAC-SHA256 form")
	}
	return auth, nil
}

// verifySigV4 checks a request as AWS does: a credential it issued and that has not expired, a scope for this
// service and day, a recent date, and a signature it can recompute. AWS documents the messages but not which
// of two faults it names first, so a test must not rely on the order here.
func verifySigV4(r *http.Request, body []byte, auth sigV4Header, now time.Time) (sessionClaims, *awsError) {
	claims, known := readSession(auth.scope.AccessKeyID, r.Header.Get(sessionHeader))
	if !known {
		return sessionClaims{}, forbidden("UnrecognizedClientException", "The security token included in the request is invalid.")
	}
	if !now.Before(time.Unix(claims.Expires, 0)) {
		return sessionClaims{}, forbidden("ExpiredTokenException", "The security token included in the request is expired")
	}
	if auth.scope.Service != bedrockSigningName {
		return sessionClaims{}, invalidSignature("Credential should be scoped to correct service: '" + bedrockSigningName + "'.")
	}
	// AWS also takes the time from a Date header. The gateway always sends X-Amz-Date, so the mock reads only that.
	signedAt, err := time.Parse(sigV4TimeFormat, r.Header.Get(dateHeader))
	if err != nil {
		return sessionClaims{}, forbidden("IncompleteSignature",
			"Authorization header requires existence of either a 'X-Amz-Date' or a 'Date' header.")
	}
	if refusal := checkSigV4Date(auth.scope.Date, signedAt, now); refusal != nil {
		return sessionClaims{}, refusal
	}
	if name := unsignedHeader(r, auth.signedHeaders); name != "" {
		return sessionClaims{}, invalidSignature("'" + name + "' must be a 'SignedHeader' in the AWS Authorization.")
	}
	want := sigV4Signature(syntheticSecret(auth.scope.AccessKeyID), auth.scope, signedAt,
		canonicalRequest(r, auth.signedHeaders, body))
	if !isCanonicalList(r, auth.signedHeaders) || !hmac.Equal([]byte(want), []byte(auth.signature)) {
		return sessionClaims{}, invalidSignature("The request signature we calculated does not match the signature you provided. " +
			"Check your AWS Secret Access Key and signing method. Consult the service documentation for details.")
	}
	return claims, nil
}

func checkSigV4Date(scopeDate string, signedAt, now time.Time) *awsError {
	at, current := signedAt.Format(sigV4TimeFormat), now.UTC().Format(sigV4TimeFormat)
	switch {
	case scopeDate != signedAt.Format("20060102"):
		return invalidSignature("Date in Credential scope does not match YYYYMMDD from ISO-8601 version of date from HTTP: '" +
			scopeDate + "' != '" + at + "'.")
	case signedAt.Before(now.Add(-sigV4Skew)):
		return invalidSignature("Signature expired: " + at + " is now earlier than " +
			now.UTC().Add(-sigV4Skew).Format(sigV4TimeFormat) + " (" + current + " - 5 min.)")
	case signedAt.After(now.Add(sigV4Skew)):
		return invalidSignature("Signature not yet current: " + at + " is still later than " +
			now.UTC().Add(sigV4Skew).Format(sigV4TimeFormat) + " (" + current + " + 5 min.)")
	}
	return nil
}

// unsignedHeader names a header that has to be signed and is not: host, and every x-amz- header that arrived.
func unsignedHeader(r *http.Request, signed []string) string {
	required := []string{"host"}
	for name := range r.Header {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-amz-") {
			required = append(required, lower)
		}
	}
	slices.Sort(required)
	for _, name := range required {
		if !slices.Contains(signed, name) {
			return name
		}
	}
	return ""
}

// isCanonicalList reports whether the list is one AWS's rules allow: sorted, each name once, and only headers
// that arrived. The mock answers any other list as it does a wrong signature.
func isCanonicalList(r *http.Request, signed []string) bool {
	for i, name := range signed {
		if i > 0 && signed[i-1] >= name {
			return false
		}
		if name != "host" && len(r.Header.Values(name)) == 0 {
			return false
		}
	}
	return true
}

// canonicalRequest rebuilds the text the client signed from the request as it arrived. The path is encoded
// again on top of the client's own encoding, which AWS does for every service but S3. The path must have no
// dot segments or doubled slashes, which signers normalize and no route here has.
func canonicalRequest(r *http.Request, signedHeaders []string, body []byte) string {
	var headers strings.Builder
	for _, name := range signedHeaders {
		values := []string{r.Host}
		if name != "host" {
			values = slices.Clone(r.Header.Values(name))
		}
		for i, value := range values {
			values[i] = strings.Join(strings.Fields(value), " ")
		}
		headers.WriteString(name + ":" + strings.Join(values, ",") + "\n")
	}
	payload := sha256.Sum256(body)
	return strings.Join([]string{
		r.Method,
		awsURIEncode(r.URL.EscapedPath(), true),
		canonicalQuery(r.URL.RawQuery),
		headers.String(),
		strings.Join(signedHeaders, ";"),
		hex.EncodeToString(payload[:]),
	}, "\n")
}

func canonicalQuery(raw string) string {
	if raw == "" {
		return ""
	}
	var pairs [][2]string
	for _, field := range strings.Split(raw, "&") {
		key, value, _ := strings.Cut(field, "=")
		pairs = append(pairs, [2]string{canonicalQueryPart(key), canonicalQueryPart(value)})
	}
	slices.SortFunc(pairs, func(a, b [2]string) int {
		if c := strings.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return strings.Compare(a[1], b[1])
	})
	fields := make([]string, len(pairs))
	for i, p := range pairs {
		fields[i] = p[0] + "=" + p[1]
	}
	return strings.Join(fields, "&")
}

// canonicalQueryPart encodes a value that does not decode as it is; its signature then does not match.
func canonicalQueryPart(s string) string {
	if decoded, err := url.QueryUnescape(s); err == nil {
		s = decoded
	}
	return awsURIEncode(s, false)
}

// awsURIEncode is AWS's UriEncode, which leaves fewer characters alone than net/url does.
func awsURIEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9',
			c == '-', c == '.', c == '_', c == '~', c == '/' && keepSlash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func sigV4Signature(secret string, scope sigV4Scope, signedAt time.Time, canonical string) string {
	hashed := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{
		sigV4Algorithm, signedAt.Format(sigV4TimeFormat), scope.String(), hex.EncodeToString(hashed[:]),
	}, "\n")
	key := []byte("AWS4" + secret)
	for _, part := range []string{scope.Date, scope.Region, scope.Service, sigV4Terminator} {
		key = hmacSHA256(key, part)
	}
	return hex.EncodeToString(hmacSHA256(key, toSign))
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}
