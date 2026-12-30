package session

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	pbhttp "github.com/devgianlu/go-librespot/proto/spotify/clienttoken/http/v0"
	"google.golang.org/protobuf/proto"
)

type tokenServer struct {
	asked   int
	refresh int32
}

func (s *tokenServer) RoundTrip(*http.Request) (*http.Response, error) {
	s.asked++
	body, err := proto.Marshal(&pbhttp.ClientTokenResponse{
		ResponseType: pbhttp.ClientTokenResponseType_RESPONSE_GRANTED_TOKEN_RESPONSE,
		Response: &pbhttp.ClientTokenResponse_GrantedToken{GrantedToken: &pbhttp.GrantedTokenResponse{
			Token: string(rune('a' + s.asked)), RefreshAfterSeconds: s.refresh,
		}},
	})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func TestClientTokenCache(t *testing.T) {
	srv := &tokenServer{refresh: 3600}
	client := &http.Client{Transport: srv}
	var tokens ClientTokenCache
	get := func(device string, wantCached bool, wantAsked int) string {
		t.Helper()
		token, cached, err := tokens.get(client, device)
		if err != nil || cached != wantCached || srv.asked != wantAsked {
			t.Fatalf("cached %v, asked %d times (%v), want cached %v, asked %d", cached, srv.asked, err, wantCached, wantAsked)
		}
		return token
	}

	first := get("one", false, 1)
	if again := get("one", true, 1); again != first {
		t.Fatalf("got token %q, want the kept %q", again, first)
	}
	get("two", false, 2) // the token belongs to the device
	get("two", true, 2)

	tokens.forget(first) // already replaced
	get("two", true, 2)

	tokens.until = time.Now()
	latest := get("two", false, 3)
	tokens.forget(latest)
	get("two", false, 4)
}

func TestClientTokenWithoutLifetimeIsNotKept(t *testing.T) {
	srv := &tokenServer{}
	var tokens ClientTokenCache
	for range 2 {
		if _, cached, err := tokens.get(&http.Client{Transport: srv}, "one"); err != nil || cached {
			t.Fatalf("cached %v (%v), want a new token", cached, err)
		}
	}
	if srv.asked != 2 {
		t.Fatalf("asked %d times, want 2", srv.asked)
	}
}
