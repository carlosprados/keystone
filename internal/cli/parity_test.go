package cli

import (
	"strings"
	"testing"

	ksHTTP "github.com/carlosprados/keystone/internal/adapter/http"
)

// notForTheCLI are endpoints with no keystonectl command on purpose.
var notForTheCLI = map[string]string{
	"GET /metrics": "Prometheus exposition, read by a scraper, not by a person",
	"GET /readyz":  "a probe's status code for an orchestrator; a person reads keystonectl components",
}

// TestEveryEndpointHasACommand: the root help promises that what keystonectl
// can do is exactly what the API can do. That was kept by hand, and the
// dataset endpoints arrived without commands, so the docs fell back to curl,
// which reaches neither --ssh nor the token. The route table is the source of
// truth, read the same way the OpenAPI generator reads it.
func TestEveryEndpointHasACommand(t *testing.T) {
	var help []string
	for _, cmd := range NewRootCommand().Commands() {
		help = append(help, cmd.Long)
	}
	all := strings.Join(help, "\n")

	for _, route := range ksHTTP.DocumentedRoutes() {
		for _, method := range route.Methods {
			endpoint := method + " " + route.Path
			if _, ok := notForTheCLI[endpoint]; ok {
				continue
			}
			if !strings.Contains(all, apiNote(method, route.Path)) {
				t.Errorf("%s has no keystonectl command (no command's help says %q)", endpoint, apiNote(method, route.Path))
			}
		}
	}
}
