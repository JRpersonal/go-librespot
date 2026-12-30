package session

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/events"
	"github.com/devgianlu/go-librespot/mercury"
	"github.com/devgianlu/go-librespot/player"

	"github.com/devgianlu/go-librespot/ap"
	"github.com/devgianlu/go-librespot/apresolve"
	"github.com/devgianlu/go-librespot/audio"
	"github.com/devgianlu/go-librespot/dealer"
	"github.com/devgianlu/go-librespot/login5"
	devicespb "github.com/devgianlu/go-librespot/proto/spotify/connectstate/devices"
	credentialspb "github.com/devgianlu/go-librespot/proto/spotify/login5/v3/credentials"
	"github.com/devgianlu/go-librespot/spclient"
	"golang.org/x/oauth2"
)

type Session struct {
	deviceType  devicespb.DeviceType
	deviceId    string
	clientToken string

	client *http.Client

	resolver *apresolve.ApResolver
	login5   *login5.Login5

	ap       *ap.Accesspoint
	hg       *mercury.Client
	sp       *spclient.Spclient
	dealer   *dealer.Dealer
	audioKey *audio.KeyProvider
	events   player.EventManager
}

func NewSessionFromOptions(ctx context.Context, opts *Options) (_ *Session, err error) {
	// validate device type
	if opts.DeviceType == devicespb.DeviceType_UNKNOWN {
		return nil, fmt.Errorf("missing device type")
	}

	// validate device id
	if deviceId, err := hex.DecodeString(opts.DeviceId); err != nil {
		return nil, fmt.Errorf("invalid device id: %w", err)
	} else if len(deviceId) != 20 {
		return nil, fmt.Errorf("invalid device id length: %s", opts.DeviceId)
	}

	s := Session{
		deviceType: opts.DeviceType,
		deviceId:   opts.DeviceId,
		client:     opts.Client,
	}

	if s.client == nil {
		s.client = librespot.NewHttpClient()
	}

	// use provided client token or retrieve a new one
	if len(opts.ClientToken) == 0 {
		tokens := opts.ClientTokens
		if tokens == nil {
			tokens = new(ClientTokenCache)
		}
		var cached bool
		s.clientToken, cached, err = tokens.get(s.client, s.deviceId)
		if err != nil {
			return nil, fmt.Errorf("failed obtaining client token: %w", err)
		}
		if cached {
			// Whatever a login fails on, the next one does not start from
			// the same token.
			defer func() {
				if err != nil {
					tokens.forget(s.clientToken)
				}
			}()
		}

		opts.Log.Debugf("obtained new client token: %s", s.clientToken)
	} else {
		s.clientToken = opts.ClientToken
	}

	// use provided resolver or create a new one
	if opts.Resolver != nil {
		s.resolver = opts.Resolver
	} else {
		s.resolver = apresolve.NewApResolver(opts.Log, s.client, apresolve.AccesspointPorts(opts.AccesspointPorts, opts.PreferFirewallFriendlyPorts))
	}

	// create new login5.Login5
	s.login5 = login5.NewLogin5(opts.Log, s.client, s.deviceId, s.clientToken)

	// connect to the accesspoint
	apAddr, err := s.resolver.GetAccesspoint(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed getting accesspoint from resolver: %w", err)
	}
	s.ap = ap.NewAccesspoint(opts.Log, apAddr, s.deviceId)

	// authenticate with the accesspoint using the proper credentials
	switch creds := opts.Credentials.(type) {
	case StoredCredentials:
		if err := s.ap.ConnectStored(ctx, creds.Username, creds.Data); err != nil {
			return nil, fmt.Errorf("failed authenticating accesspoint with stored credentials: %w", err)
		}
	case InteractiveCredentials:
		serverCtx, serverCancel := context.WithCancel(ctx)

		callbackPort, codeCh, err := NewOAuth2Server(serverCtx, opts.Log, creds.CallbackPort)
		if err != nil {
			serverCancel()
			return nil, fmt.Errorf("failed initializing oauth2 server: %w", err)
		}

		oauthConf := newOAuthConfig(fmt.Sprintf("http://127.0.0.1:%d/login", callbackPort))

		verifier := oauth2.GenerateVerifier()
		url := oauthConf.AuthCodeURL("", oauth2.S256ChallengeOption(verifier))
		opts.Log.Infof("to complete authentication visit the following link: %s", url)

		var code string
		select {
		case code = <-codeCh:
		case <-ctx.Done():
			serverCancel()
			return nil, fmt.Errorf("interactive authentication interrupted: %w", ctx.Err())
		}
		serverCancel()

		token, err := oauthConf.Exchange(ctx, code, oauth2.VerifierOption(verifier))
		if err != nil {
			return nil, fmt.Errorf("failed exchanging oauth2 code: %w", err)
		}

		if err := s.ap.ConnectSpotifyToken(ctx, token.Extra("username").(string), token.AccessToken); err != nil {
			return nil, fmt.Errorf("failed authenticating accesspoint interactively: %w", err)
		}
	case DeviceAuthCredentials:
		oauthConf := newOAuthConfig("")

		da, err := oauthConf.DeviceAuth(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed requesting device code: %w", err)
		}

		verificationUrl := da.VerificationURIComplete
		if verificationUrl == "" {
			verificationUrl = da.VerificationURI
		}
		opts.Log.Infof("to complete authentication visit %s and, if prompted, enter code %s", verificationUrl, da.UserCode)

		if creds.OnCode != nil {
			creds.OnCode(&DeviceAuthCode{
				VerificationUrl: verificationUrl,
				UserCode:        da.UserCode,
				ExpiresAt:       da.Expiry,
			})
		}

		// Blocks until the user approves or declines, or the code expires.
		token, err := oauthConf.DeviceAccessToken(ctx, da)
		if creds.OnCode != nil {
			creds.OnCode(nil)
		}
		if err != nil {
			return nil, fmt.Errorf("failed exchanging device code: %w", err)
		}

		// Unlike the authorization code flow, the device flow token response
		// carries no username. The accesspoint derives one from the token.
		username, _ := token.Extra("username").(string)
		if err := s.ap.ConnectSpotifyToken(ctx, username, token.AccessToken); err != nil {
			return nil, fmt.Errorf("failed authenticating accesspoint with device authorization: %w", err)
		}
	case SpotifyTokenCredentials:
		if err := s.ap.ConnectSpotifyToken(ctx, creds.Username, creds.Token); err != nil {
			return nil, fmt.Errorf("failed authenticating accesspoint with username and spotify token: %w", err)
		}
	case BlobCredentials:
		if err := s.ap.ConnectBlob(ctx, creds.Username, creds.Blob); err != nil {
			return nil, fmt.Errorf("failed authenticating accesspoint with blob: %w", err)
		}
	default:
		panic("unknown credentials")
	}

	// authenticate with login5
	if err := s.login5.Login(ctx, &credentialspb.StoredCredential{
		Username: s.ap.Username(),
		Data:     s.ap.StoredCredentials(),
	}); err != nil {
		return nil, fmt.Errorf("failed authenticating with login5: %w", err)
	}

	// initialize spclient
	if spAddr, err := s.resolver.GetSpclient(ctx); err != nil {
		return nil, fmt.Errorf("failed getting spclient from resolver: %w", err)
	} else if s.sp, err = spclient.NewSpclient(ctx, opts.Log, s.client, spAddr, s.login5.AccessToken(), s.deviceId, s.clientToken); err != nil {
		return nil, fmt.Errorf("failed initializing spclient: %w", err)
	}

	// initialize dealer
	dealerAddr, err := s.resolver.GetDealer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed getting dealer from resolver: %w", err)
	}
	s.dealer = dealer.NewDealer(opts.Log, s.client, dealerAddr, s.login5.AccessToken())

	// initialize mercury/hermes
	s.hg = mercury.NewClient(opts.Log, s.ap)

	// init audio key provider
	s.audioKey = audio.NewAudioKeyProvider(opts.Log, s.ap)

	// init event sender
	s.events, err = events.Plugin.NewEventManager(opts.Log, opts.StateStore, s.hg, s.sp, s.ap.Username())
	if err != nil {
		return nil, fmt.Errorf("failed initializing event sender: %w", err)
	}

	return &s, nil
}

// ErrCredentialAccountMismatch reports that a stored credential logged in as
// another account than the one it was handed in for.
var ErrCredentialAccountMismatch = errors.New("the credential belongs to another account")

// AccessTokenFor mints an access token for another account from its stored
// credential (the reusable blob a session persists), on a Login5 of its own.
// This session is not touched: no access point connection is made for the
// other account and no Connect device is registered, so its other devices see
// nothing. The token lets a controller that keeps several household logins
// ask the Web API about one of them without switching the daemon to it. The
// login must name the account it was asked for, so an answer is never filed
// under the wrong account.
func (s *Session) AccessTokenFor(ctx context.Context, username string, data []byte) (string, error) {
	l5 := s.login5.Fork()
	if err := l5.Login(ctx, &credentialspb.StoredCredential{Username: username, Data: data}); err != nil {
		return "", err
	}
	if got := l5.Username(); !strings.EqualFold(got, username) {
		return "", fmt.Errorf("%w: asked for %s, logged in as %s", ErrCredentialAccountMismatch,
			librespot.ObfuscateUsername(username), librespot.ObfuscateUsername(got))
	}
	return l5.AccessToken()(ctx, false)
}

func (s *Session) Close() {
	s.events.Close()
	s.dealer.Close()
	s.ap.Close()
}
