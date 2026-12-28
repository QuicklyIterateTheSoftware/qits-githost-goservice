package forge

import (
	"net/url"
	"os"
	"strings"
)

// SignedIn reports whether the credential store holds a sign-in for host. It
// says nothing of whether the forge still takes it.
func (g *Git) SignedIn(host string) (bool, error) {
	raw, err := os.ReadFile(g.Credentials)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		// Never report a line that does not parse: it holds a secret.
		if u, err := url.Parse(strings.TrimSpace(line)); err == nil && u.User != nil && strings.EqualFold(u.Host, host) {
			return true, nil
		}
	}
	return false, nil
}
