package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/service"
)

type failingSSHResolver struct{}

func (failingSSHResolver) Resolve(context.Context, kwt.SSHResolveRequest) (kwt.SSHRouteSnapshot, error) {
	return kwt.SSHRouteSnapshot{}, errors.New("resolve failed")
}

// The log hides secrets it finds in the invocation environment, so a failure
// must arrive with that environment.
func TestSSHResolveFailureReportsTheInvocationEnvironment(t *testing.T) {
	var reported kwt.ExpansionContext
	handler := NewServer(ServerOptions{
		Token: "secret", ExpectedHost: "daemon.test", Status: &testStatusProvider{status: Status{State: StateReady}},
		SSHResolver: failingSSHResolver{},
		ReportError: func(_ string, _ *service.Error, expansion kwt.ExpansionContext) { reported = expansion },
	})
	body, err := json.Marshal(kwt.SSHResolveRequest{
		Environment: []string{"API_TOKEN=private=value"}, WorkingDirectory: t.TempDir(),
	})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://daemon.test/api/v1/ssh/resolve", strings.NewReader(string(body)))
	request.Header.Set("Authorization", "Bearer secret")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	assert.NotEqual(t, http.StatusOK, response.Code)
	assert.Equal(t, "private=value", reported.Environment["API_TOKEN"], response.Body.String())
}
