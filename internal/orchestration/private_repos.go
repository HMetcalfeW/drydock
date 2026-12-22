package orchestration

import "errors"

const (
	// maxPrivateRepositories is the chart schema's bound on orchestration.privateRepositories.
	maxPrivateRepositories = 32
	// credentialKey is the only key of a credential Secret that the admission policy lets an Agent name.
	credentialKey = "authorization"
)

var errPrivateRef = errors.New("a private repository takes a full commit; resolve the branch with your own credential (git ls-remote) and pass commit")

// checkPrivateRepositories checks the map of repository URL to Secret name. Its errors print neither side of
// an entry, since a swapped pair would print the Secret name as a URL.
func checkPrivateRepositories(repositories map[string]string) error {
	if len(repositories) > maxPrivateRepositories {
		return errors.New("too many private repositories")
	}
	for url, secret := range repositories {
		if _, _, err := parseWorkspaceURL(url); err != nil || !validDNSName(secret) {
			return errors.New("a private repository is not an https://github.com/<owner>/<repo> URL with a Secret name that is a DNS subdomain")
		}
	}
	return nil
}

// secretFor is the name of the credential Secret of a listed private repository, or "" for any other URL.
// The URL is matched byte for byte.
func (r *runs) secretFor(url string) string { return r.private[url] }
