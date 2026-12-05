// Package alias is the second host name of the Go githost during the cutover
// (qits-3156): the variant application qits-githost-goalias serves
// githost-go.qits.<domain> and forwards every request, unchanged, to the main
// application. One application can carry only one host name on the edge, and
// consumers with a githost-go-* toggle on still call githost-go until the
// toggles go (qits-3168), which removes this package too.
//
// It checks no credential itself: it adds nothing and skips nothing, because
// the main application checks every request it forwards, as it checks a direct
// one.
package alias

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
)

// Application is the variant's application name (.config/qits/deployments.alias.yml).
const Application = "qits-githost-goalias"

// Main is the application the variant forwards to.
const Main = "qits-githost-goservice"

// Upstream answers the main application's wire address when this process is
// the variant, else "". The deployer gives every container its application
// name and environment (QITS_APPLICATION, QITS_ENVIRONMENT).
func Upstream(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv("QITS_APPLICATION") != Application {
		return ""
	}
	env := getenv("QITS_ENVIRONMENT")
	if env == "" {
		env = "dev"
	}
	return "http://" + env + "-" + Main + ":8080"
}

// Handler forwards every request to upstream. It streams both ways and
// flushes at once, so a clone or a push is never held in memory.
func Handler(upstream string) (http.Handler, error) {
	target, err := url.Parse(upstream)
	if err != nil {
		return nil, err
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	return proxy, nil
}
