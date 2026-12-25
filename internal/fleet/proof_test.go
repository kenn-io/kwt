package fleet

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// provingHub answers the proof as a real hub does and leaves the rest to next.
func provingHub(next http.HandlerFunc) http.Handler {
	hub := NewServer(ServerOptions{Token: "secret"})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == provePath {
			hub.ServeHTTP(w, r)
			return
		}
		next(w, r)
	})
}

func TestClientWorksWithTheHub(t *testing.T) {
	server := httptest.NewServer(NewServer(ServerOptions{
		Store: NewFileStore(filepath.Join(t.TempDir(), "state.json")), Token: "secret",
	}))
	defer server.Close()
	client := NewClient(ClientOptions{HubURL: server.URL, Token: "secret"})

	require.NoError(t, client.Publish(t.Context(), testManifest("host-a", "Host-A", "darwin/arm64", "github.com/kenn-io/kwt", "branch", "topic", "aaa")))
	state, _, _, err := client.State(t.Context(), "")
	require.NoError(t, err)
	require.Len(t, state.Hosts, 1)
	require.NoError(t, client.Forget(t.Context(), "host-a"))
}

// While the hub is stopped, another account on its machine can listen on its
// port and answer anything.
func TestClientSendsNothingToAServerWithoutTheToken(t *testing.T) {
	for _, tt := range []struct {
		name   string
		answer http.HandlerFunc
		want   string
	}{
		{"accepts everything", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, map[string]any{}) }, "did not prove"},
		{"older hub", func(w http.ResponseWriter, r *http.Request) {
			// Before the proof existed, the hub had no such path.
			http.NotFound(w, r)
		}, "update kwt on the hub machine"},
		{"returns the client's own proof", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			_, _ = w.Write(bytes.ReplaceAll(body, []byte(`"client"`), []byte(`"hub"`)))
		}, "did not prove"},
		{"another token", NewServer(ServerOptions{Token: "other"}).ServeHTTP, "rejected this machine's token"},
		{"redirects", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}, "redirect"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var seen strings.Builder
			var paths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				_ = r.Header.Write(&seen)
				seen.Write(body)
				paths = append(paths, r.URL.Path)
				r.Body = io.NopCloser(bytes.NewReader(body))
				tt.answer(w, r)
			}))
			defer server.Close()
			client := NewClient(ClientOptions{HubURL: server.URL, Token: "secret"})

			_, _, _, stateErr := client.State(t.Context(), "")
			publishErr := client.Publish(t.Context(), testManifest("host-a", "Host-A", "darwin/arm64", "github.com/kenn-io/kwt", "branch", "topic", "aaa"))
			forgetErr := client.Forget(t.Context(), "host-a")

			for _, err := range []error{stateErr, publishErr, forgetErr} {
				require.ErrorContains(t, err, tt.want)
			}
			assert.Equal(t, []string{provePath, provePath, provePath}, paths)
			assert.NotContains(t, seen.String(), "secret")
			assert.NotContains(t, seen.String(), "github.com/kenn-io/kwt")
		})
	}
}

// Without this, anyone who reaches the hub could collect answers and try tokens
// against them offline.
func TestHubProvesItselfOnlyToAClientWithTheToken(t *testing.T) {
	challenge := bytes.Repeat([]byte{7}, challengeSize)
	valid := proofRequest{Challenge: challenge, Client: proofMAC("secret", clientProof, challenge)}
	for _, tt := range []struct {
		name    string
		token   string
		request proofRequest
		want    int
	}{
		{"valid", "secret", valid, http.StatusOK},
		{"no proof", "secret", proofRequest{Challenge: challenge}, http.StatusUnauthorized},
		{"hub's own answer", "secret", proofRequest{Challenge: challenge, Client: proofMAC("secret", hubProof, challenge)}, http.StatusUnauthorized},
		{"another challenge", "secret", proofRequest{Challenge: bytes.Repeat([]byte{8}, challengeSize), Client: valid.Client}, http.StatusUnauthorized},
		{"short challenge", "secret", proofRequest{Challenge: []byte{1}, Client: proofMAC("secret", clientProof, []byte{1})}, http.StatusUnauthorized},
		{"hub without a token", "", proofRequest{Challenge: challenge, Client: proofMAC("", clientProof, challenge)}, http.StatusUnauthorized},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			NewServer(ServerOptions{Token: tt.token}).ServeHTTP(recorder,
				httptest.NewRequestWithContext(t.Context(), http.MethodPost, provePath, bytes.NewReader(encodeJSON(t, tt.request))))
			assert.Equal(t, tt.want, recorder.Code)
		})
	}
}
