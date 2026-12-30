package session

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	librespot "github.com/devgianlu/go-librespot"
	pbdata "github.com/devgianlu/go-librespot/proto/spotify/clienttoken/data/v0"
	pbhttp "github.com/devgianlu/go-librespot/proto/spotify/clienttoken/http/v0"
	"google.golang.org/protobuf/proto"
)

// ClientTokenCache keeps the client token of this device between sessions. The
// token belongs to the device, not to the account, and asking for it takes a
// TLS handshake of its own, seconds on a small ARM processor. Tokens stay in
// memory only.
type ClientTokenCache struct {
	mu       sync.Mutex
	deviceId string
	token    string
	until    time.Time
}

// get returns the cached token while Spotify considers it fresh, or asks for a
// new one. cached tells which of the two it was.
func (t *ClientTokenCache) get(c *http.Client, deviceId string) (token string, cached bool, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && t.deviceId == deviceId && time.Now().Before(t.until) {
		return t.token, true, nil
	}
	token, fresh, err := retrieveClientToken(c, deviceId)
	if err != nil {
		return "", false, err
	}
	t.deviceId, t.token, t.until = deviceId, token, time.Now().Add(fresh)
	return token, false, nil
}

// forget drops the token, unless it has been replaced meanwhile.
func (t *ClientTokenCache) forget(token string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token == token {
		t.token = ""
	}
}

// retrieveClientToken asks Spotify for a client token and returns it with the
// time it may be used before it should be renewed.
func retrieveClientToken(c *http.Client, deviceId string) (string, time.Duration, error) {
	body, err := proto.Marshal(&pbhttp.ClientTokenRequest{
		RequestType: pbhttp.ClientTokenRequestType_REQUEST_CLIENT_DATA_REQUEST,
		Request: &pbhttp.ClientTokenRequest_ClientData{
			ClientData: &pbhttp.ClientDataRequest{
				ClientId:      librespot.ClientIdHex,
				ClientVersion: librespot.SpotifyLikeClientVersion(),
				Data: &pbhttp.ClientDataRequest_ConnectivitySdkData{
					ConnectivitySdkData: &pbdata.ConnectivitySdkData{
						DeviceId:             deviceId,
						PlatformSpecificData: librespot.GetPlatformSpecificData(),
					},
				},
			},
		},
	})
	if err != nil {
		return "", 0, fmt.Errorf("failed marshalling ClientTokenRequest: %w", err)
	}

	reqUrl, err := url.Parse("https://clienttoken.spotify.com/v1/clienttoken")
	if err != nil {
		return "", 0, fmt.Errorf("invalid clienttoken url: %w", err)
	}

	resp, err := c.Do(&http.Request{
		Method: "POST",
		URL:    reqUrl,
		Header: http.Header{
			"Accept":     []string{"application/x-protobuf"},
			"User-Agent": []string{librespot.UserAgent()},
		},
		Body: io.NopCloser(bytes.NewReader(body)),
	})
	if err != nil {
		return "", 0, fmt.Errorf("failed requesting clienttoken: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return "", 0, fmt.Errorf("invalid status code from clienttoken: %d", resp.StatusCode)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", 0, fmt.Errorf("failed reading clienttoken response: %w", err)
	}

	var protoResp pbhttp.ClientTokenResponse
	if err := proto.Unmarshal(respBody, &protoResp); err != nil {
		return "", 0, fmt.Errorf("faield unmarshalling clienttoken response: %w", err)
	}

	switch protoResp.ResponseType {
	case pbhttp.ClientTokenResponseType_RESPONSE_GRANTED_TOKEN_RESPONSE:
		granted := protoResp.GetGrantedToken()
		return granted.Token, time.Duration(granted.RefreshAfterSeconds) * time.Second, nil
	case pbhttp.ClientTokenResponseType_RESPONSE_CHALLENGES_RESPONSE:
		return "", 0, fmt.Errorf("clienttoken challenge not supported")
	default:
		return "", 0, fmt.Errorf("unknown clienttoken response type: %v", protoResp.ResponseType)
	}
}
