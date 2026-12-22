package mockllm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSigHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func issue(t *testing.T, session BedrockSession) BedrockCredentials {
	t.Helper()
	creds, err := IssueBedrockCredentials(session)
	require.NoError(t, err)
	return creds
}

// signing holds what a test signs differently from the gateway. Zero values sign a good request.
type signing struct {
	region, service, scopeDate string
	at                         time.Time
	headers                    []string
}

// signWith signs req in place, as an AWS client would for this body.
func signWith(req *http.Request, body string, creds BedrockCredentials, s signing) {
	if s.region == "" {
		s.region = testRegion
	}
	if s.service == "" {
		s.service = bedrockSigningName
	}
	if s.at.IsZero() {
		s.at = time.Now()
	}
	s.at = s.at.UTC()
	if s.scopeDate == "" {
		s.scopeDate = s.at.Format("20060102")
	}
	if s.headers == nil {
		s.headers = []string{"host", "x-amz-date", "x-amz-security-token"}
	}
	req.Header.Set(dateHeader, s.at.Format(sigV4TimeFormat))
	req.Header.Set(sessionHeader, creds.SessionToken)
	scope := sigV4Scope{Date: s.scopeDate, Region: s.region, Service: s.service, AccessKeyID: creds.AccessKeyID}
	signature := sigV4Signature(creds.SecretKey, scope, s.at, canonicalRequest(req, s.headers, []byte(body)))
	req.Header.Set("Authorization", sigV4Algorithm+" Credential="+creds.AccessKeyID+"/"+scope.String()+
		", SignedHeaders="+strings.Join(s.headers, ";")+", Signature="+signature)
}

// signedBy returns the headers of a signed POST of body to the Messages route of the server at base.
func signedBy(t *testing.T, base, body string, creds BedrockCredentials, s signing) map[string]string {
	t.Helper()
	return signedFor(t, base+bedrockURL, body, creds, s)
}

// signedFor is signedBy for any URL.
func signedFor(t *testing.T, target, body string, creds BedrockCredentials, s signing) map[string]string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, http.NoBody)
	require.NoError(t, err)
	signWith(req, body, creds, s)
	headers := map[string]string{}
	for name := range req.Header {
		headers[name] = req.Header.Get(name)
	}
	return headers
}

func signedHeaders(t *testing.T, base, body string) map[string]string {
	t.Helper()
	return signedBy(t, base, body, issue(t, BedrockSession{Expires: time.Now().Add(time.Hour)}), signing{})
}

func postBedrock(t *testing.T, base, body string) reply {
	t.Helper()
	return do(t, http.MethodPost, base+bedrockURL, body, signedHeaders(t, base, body))
}

// TestSigV4PublishedExample checks the arithmetic against AWS's own worked example, the IAM ListUsers request
// in its Signature Version 4 documentation, so a mistake shared by the signer and the verifier cannot hide.
func TestSigV4PublishedExample(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"https://iam.amazonaws.com/?Version=2010-05-08&Action=ListUsers", http.NoBody)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set(dateHeader, "20150830T123600Z")
	canonical := canonicalRequest(req, []string{"content-type", "host", "x-amz-date"}, nil)
	assert.Equal(t, "f536975d06c0309214f805bb90ccff089219ecd68b2577efef23edd43b7e1a59", hashOf(canonical), canonical)

	signedAt := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	scope := sigV4Scope{Date: "20150830", Region: "us-east-1", Service: "iam"}
	assert.Equal(t, "5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7",
		sigV4Signature("wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", scope, signedAt, canonical))
}

func TestCanonicalRequest(t *testing.T) {
	tests := []struct {
		name, target, wantPath, wantQuery string
	}{
		{"a plain path", "/anthropic/v1/messages", "/anthropic/v1/messages", ""},
		{"a colon is encoded once more than the client sent it", "/model/a:0/converse", "/model/a%3A0/converse", ""},
		{"an escape is encoded twice", "/model/a%2Fb/converse", "/model/a%252Fb/converse", ""},
		{"the query is sorted by name and then value", "/?b=2&a=2&a=1", "/", "a=1&a=2&b=2"},
		{"a name with no value", "/?acl", "/", "acl="},
		{"a query value is encoded as AWS does it", "/?k=a+b%2Fc~", "/", "k=a%20b%2Fc~"},
		{"a query value that does not decode is kept", "/?k=%zz", "/", "k=%25zz"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.target, http.NoBody)
			lines := strings.Split(canonicalRequest(req, []string{"host"}, nil), "\n")
			assert.Equal(t, tc.wantPath, lines[1])
			assert.Equal(t, tc.wantQuery, lines[2])
		})
	}

	t.Run("header values are trimmed, collapsed and joined", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://mock:8080/", http.NoBody)
		req.Header["X-Amz-Meta"] = []string{"  a   b ", "c"}
		lines := strings.Split(canonicalRequest(req, []string{"host", "x-amz-meta"}, nil), "\n")
		assert.Equal(t, []string{"host:mock:8080", "x-amz-meta:a b,c", "", "host;x-amz-meta"}, lines[3:7])
	})
}

func TestParseSigV4(t *testing.T) {
	const scope = "20260101/us-east-1/bedrock/aws4_request"
	header := func(scope string) string {
		return "AWS4-HMAC-SHA256 Credential=K/" + scope + ", SignedHeaders=content-type;host, Signature=" + testSigHex
	}
	want := sigV4Header{
		scope:         sigV4Scope{Date: "20260101", Region: "us-east-1", Service: "bedrock", AccessKeyID: "K"},
		signedHeaders: []string{"content-type", "host"},
		signature:     testSigHex,
	}
	tests := []struct {
		name    string
		header  string
		wantErr error
	}{
		{"valid", header(scope), nil},
		{"valid, no space after a comma", strings.ReplaceAll(header(scope), ", ", ","), nil},
		{"empty", "", errSigV4Missing},
		{"blank", "   ", errSigV4Missing},
		{"bearer", "Bearer abc", errSigV4Malformed},
		{"other algorithm", strings.Replace(header(scope), "SHA256", "SHA512", 1), errSigV4Malformed},
		{"short date", header("2026/us-east-1/bedrock/aws4_request"), errSigV4Malformed},
		{"wrong terminator", header("20260101/us-east-1/bedrock/aws5_request"), errSigV4Malformed},
		{"missing service", header("20260101/us-east-1/aws4_request"), errSigV4Malformed},
		{"uppercase region", header("20260101/US-EAST-1/bedrock/aws4_request"), errSigV4Malformed},
		{"no signed headers", strings.Replace(header(scope), "SignedHeaders=content-type;host, ", "", 1), errSigV4Malformed},
		{"empty signed headers", strings.Replace(header(scope), "content-type;host", "", 1), errSigV4Malformed},
		{"short signature", strings.Replace(header(scope), testSigHex, "abc123", 1), errSigV4Malformed},
		{"non-hex signature", strings.Replace(header(scope), testSigHex, strings.Repeat("g", 64), 1), errSigV4Malformed},
		{"trailing junk", header(scope) + ", Extra=1", errSigV4Malformed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSigV4(tc.header)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestIssueBedrockCredentials(t *testing.T) {
	session := BedrockSession{Expires: time.Now().Add(time.Hour), Models: []string{testModelID}}
	a, b := issue(t, session), issue(t, session)
	assert.NotEqual(t, a.AccessKeyID, b.AccessKeyID)
	assert.NotEqual(t, a.SecretKey, b.SecretKey)
	assert.NotEqual(t, a.SessionToken, b.SessionToken)
	assert.Regexp(t, `^E2E[A-Z2-7]{26,}$`, a.AccessKeyID, "never the shape of a real access key ID")
	assert.Len(t, a.SecretKey, 40)
	for _, value := range []string{a.AccessKeyID, a.SecretKey, a.SessionToken} {
		assert.Regexp(t, `^[A-Za-z0-9._-]+$`, value, "safe in a header, a Secret and a shell variable")
	}

	claims, ok := readSession(a.AccessKeyID, a.SessionToken)
	require.True(t, ok)
	assert.True(t, claims.allows(testModelID))
	assert.False(t, claims.allows("another-model"))
	_, ok = readSession(b.AccessKeyID, a.SessionToken)
	assert.False(t, ok, "a token belongs to one access key")
}

// TestBedrockVerifiesSignature sends one good request with one thing wrong and checks how it is refused.
func TestBedrockVerifiesSignature(t *testing.T) {
	const (
		unknown  = "UnrecognizedClientException"
		badSig   = "InvalidSignatureException"
		mismatch = "The request signature we calculated does not match the signature you provided."
	)
	now := time.Now()
	good := BedrockSession{Expires: now.Add(time.Hour)}
	tests := []struct {
		name      string
		session   BedrockSession
		creds     func(*BedrockCredentials)
		signing   signing
		after     func(headers map[string]string) // changes the request once it is signed
		body      string                          // sent in place of the signed body
		wantType  string                          // empty: accepted
		wantInMsg string
	}{
		{name: "a good request", session: good},
		{name: "a good request, four minutes old", session: good, signing: signing{at: now.Add(-4 * time.Minute)}},
		{name: "a good request, for the only model allowed",
			session: BedrockSession{Expires: now.Add(time.Hour), Models: []string{testModelID}}},
		{name: "the wrong secret key", session: good,
			creds:    func(c *BedrockCredentials) { c.SecretKey = strings.Repeat("0", 40) },
			wantType: badSig, wantInMsg: mismatch},
		{name: "a changed body", session: good, body: messagesBody(testModelID, `,"stream":true`),
			wantType: badSig, wantInMsg: mismatch},
		{name: "a changed region", session: good,
			after: func(h map[string]string) {
				h["Authorization"] = strings.Replace(h["Authorization"], testRegion, "eu-west-2", 1)
			},
			wantType: badSig, wantInMsg: mismatch},
		{name: "an access key the mock did not issue", session: good,
			creds:    func(c *BedrockCredentials) { c.AccessKeyID = "AKIAEXAMPLEEXAMPLE0" },
			wantType: unknown, wantInMsg: "The security token included in the request is invalid"},
		{name: "a real-looking key with a token made for it", session: good,
			creds: func(c *BedrockCredentials) {
				payload, _, _ := strings.Cut(c.SessionToken, ".")
				c.AccessKeyID = "ASIAEXAMPLEEXAMPLE0"
				c.SessionToken = payload + "." + sessionMAC(c.AccessKeyID, payload)
			},
			wantType: unknown, wantInMsg: "is invalid"},
		{name: "an altered session token", session: good,
			creds:    func(c *BedrockCredentials) { c.SessionToken = "x" + c.SessionToken },
			wantType: unknown, wantInMsg: "is invalid"},
		{name: "no session token", session: good,
			after:    func(h map[string]string) { delete(h, sessionHeader) },
			wantType: unknown, wantInMsg: "is invalid"},
		{name: "an expired session", session: BedrockSession{Expires: now.Add(-time.Second)},
			wantType: "ExpiredTokenException", wantInMsg: "The security token included in the request is expired"},
		{name: "a scope for another service", session: good, signing: signing{service: "bedrock-runtime"},
			wantType: badSig, wantInMsg: "Credential should be scoped to correct service: 'bedrock'"},
		{name: "a scope for another day", session: good, signing: signing{scopeDate: "20200101"},
			wantType: badSig, wantInMsg: "Date in Credential scope does not match"},
		{name: "no date", session: good,
			after:    func(h map[string]string) { delete(h, dateHeader) },
			wantType: "IncompleteSignature", wantInMsg: "X-Amz-Date"},
		{name: "signed six minutes ago", session: good, signing: signing{at: now.Add(-6 * time.Minute)},
			wantType: badSig, wantInMsg: "Signature expired: "},
		{name: "signed six minutes ahead", session: good, signing: signing{at: now.Add(6 * time.Minute)},
			wantType: badSig, wantInMsg: "Signature not yet current: "},
		{name: "the session token is not signed", session: good, signing: signing{headers: []string{"host", "x-amz-date"}},
			wantType: badSig, wantInMsg: "'x-amz-security-token' must be a 'SignedHeader'"},
		{name: "the host is not signed", session: good, signing: signing{headers: []string{"x-amz-date", "x-amz-security-token"}},
			wantType: badSig, wantInMsg: "'host' must be a 'SignedHeader'"},
		{name: "signed headers out of order", session: good,
			signing:  signing{headers: []string{"x-amz-security-token", "x-amz-date", "host"}},
			wantType: badSig, wantInMsg: mismatch},
		{name: "a signed header listed twice", session: good,
			signing:  signing{headers: []string{"host", "host", "x-amz-date", "x-amz-security-token"}},
			wantType: badSig, wantInMsg: mismatch},
		{name: "a signed header that never arrived", session: good,
			signing:  signing{headers: []string{"host", "x-absent", "x-amz-date", "x-amz-security-token"}},
			wantType: badSig, wantInMsg: mismatch},
		{name: "signed headers reordered on the way", session: good,
			after: func(h map[string]string) {
				h["Authorization"] = strings.Replace(h["Authorization"], "SignedHeaders=host;x-amz-date;x-amz-security-token",
					"SignedHeaders=x-amz-security-token;x-amz-date;host", 1)
				require.Contains(t, h["Authorization"], "SignedHeaders=x-amz-security-token;")
			},
			wantType: badSig, wantInMsg: mismatch},
		{name: "an unsigned x-amz header added on the way", session: good,
			after:    func(h map[string]string) { h["X-Amz-Extra"] = "1" },
			wantType: badSig, wantInMsg: "'x-amz-extra' must be a 'SignedHeader'"},
		{name: "a model the session does not allow",
			session:  BedrockSession{Expires: now.Add(time.Hour), Models: []string{"another-model"}},
			wantType: "AccessDeniedException", wantInMsg: "not authorized to perform: bedrock:InvokeModel on resource: " + testModelID},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, logs := newTestServer(t)
			creds := issue(t, tc.session)
			if tc.creds != nil {
				tc.creds(&creds)
			}
			body := messagesBody(testModelID, "")
			headers := signedBy(t, ts.URL, body, creds, tc.signing)
			if tc.after != nil {
				tc.after(headers)
			}
			if tc.body != "" {
				body = tc.body
			}
			resp := do(t, http.MethodPost, ts.URL+bedrockURL, body, headers)
			st := getStats(t, ts.URL).Bedrock
			require.NotNil(t, st)
			if tc.wantType == "" {
				require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
				assert.Equal(t, 1, st.Messages)
				assert.Zero(t, st.Rejected)
				assert.Empty(t, st.Rejections)
				return
			}
			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
			assert.Equal(t, tc.wantType, resp.Header.Get("X-Amzn-ErrorType"), resp.body)
			assert.Contains(t, resp.body, tc.wantInMsg)
			assert.Equal(t, map[string]int{tc.wantType: 1}, st.Rejections)
			assert.Equal(t, 1, st.Rejected)
			assert.Zero(t, st.Messages)
			assert.Nil(t, st.Last, "a refused request records no scope")
			for _, secret := range []string{creds.AccessKeyID, creds.SecretKey, creds.SessionToken} {
				assert.NotContains(t, resp.body, secret)
				assert.NotContains(t, logs.String(), secret)
			}
		})
	}
}

// TestBedrockDeniedModelNamesTheAction checks the action a policy has to allow, which differs for a stream.
func TestBedrockDeniedModelNamesTheAction(t *testing.T) {
	for extra, action := range map[string]string{
		"":               "bedrock:InvokeModel",
		`,"stream":true`: "bedrock:InvokeModelWithResponseStream",
	} {
		t.Run(action, func(t *testing.T) {
			ts, _ := newTestServer(t)
			creds := issue(t, BedrockSession{Expires: time.Now().Add(time.Hour), Models: []string{"another-model"}})
			body := messagesBody(testModelID, extra)
			resp := do(t, http.MethodPost, ts.URL+bedrockURL, body, signedBy(t, ts.URL, body, creds, signing{}))
			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
			assert.Contains(t, resp.body, "not authorized to perform: "+action+" on resource: "+testModelID)
		})
	}
}
