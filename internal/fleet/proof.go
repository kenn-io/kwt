package fleet

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// The hub listens on a fixed local port. While it is stopped, another account on
// its machine can take that port and would receive the token of every client.
// So a client first sends a random challenge, and only a hub that has the token
// can answer it. The client proves itself in the same request. Otherwise anyone
// who reaches the hub could collect answers and try tokens against them.
const (
	provePath     = "/api/v1/prove"
	challengeSize = 32
	maxProofBytes = 4 << 10

	clientProof = "kwt sync client v1"
	hubProof    = "kwt sync hub v1"
)

var errHubUnproven = errors.New("the sync hub did not prove that it has your token, so kwt did not send it; " +
	"update kwt on the hub machine, and check that kwt sync serve is what runs there")

type proofRequest struct {
	Challenge []byte `json:"challenge"`
	Client    []byte `json:"client"`
}

type proofResponse struct {
	Hub []byte `json:"hub"`
}

// proofMAC names the side that proves itself, so neither can return the other's.
func proofMAC(token, side string, challenge []byte) []byte {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(side))
	mac.Write(challenge)
	return mac.Sum(nil)
}

func (s *server) handleProve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var request proofRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxProofBytes)).Decode(&request)
	if err != nil || s.token == "" || len(request.Challenge) != challengeSize ||
		!hmac.Equal(request.Client, proofMAC(s.token, clientProof, request.Challenge)) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, proofResponse{Hub: proofMAC(s.token, hubProof, request.Challenge)})
}

// proveHub runs before each request that carries the token.
func (c *Client) proveHub(ctx context.Context) error {
	challenge := make([]byte, challengeSize)
	if _, err := rand.Read(challenge); err != nil {
		return fmt.Errorf("check sync hub: %w", err)
	}
	body, err := json.Marshal(proofRequest{Challenge: challenge, Client: proofMAC(c.token, clientProof, challenge)})
	if err != nil {
		return fmt.Errorf("check sync hub: %w", err)
	}
	request, err := c.newRequestWithoutToken(ctx, http.MethodPost, provePath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("check sync hub: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return errors.New("the sync hub rejected this machine's token; configure the same token on both")
	case response.StatusCode == http.StatusNotFound:
		return errHubUnproven
	case !successStatus(response.StatusCode):
		return responseError("check sync hub", response)
	}
	var answer proofResponse
	if json.NewDecoder(io.LimitReader(response.Body, maxProofBytes)).Decode(&answer) != nil ||
		!hmac.Equal(answer.Hub, proofMAC(c.token, hubProof, challenge)) {
		return errHubUnproven
	}
	return nil
}
