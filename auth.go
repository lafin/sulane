package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-github/v94/github"
)

// newTransport returns an HTTP transport that pings idle HTTP/2 connections, so a connection that died silently is
// closed before the 30 s client timeout instead of being reused.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		HTTP2:               &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second},
	}
}

// GetClient - get github client instance
func GetClient(githubToken string, transport http.RoundTripper) (*github.Client, error) {
	client, err := github.NewClient(github.WithAuthToken(githubToken), github.WithTransport(transport), github.WithTimeout(30*time.Second))
	if err != nil {
		return nil, fmt.Errorf("new client: %w", err)
	}
	return client, nil
}

// checkLogin returns an error unless the token belongs to login. Own reviews and own pull requests are recognized by
// login, so a wrong one would approve the same pull request on every -watch pass.
func checkLogin(ctx context.Context, client *github.Client, login string) error {
	user, _, err := client.Users.Get(ctx, "")
	if err != nil {
		return fmt.Errorf("check the token: %w", err)
	}
	if !strings.EqualFold(user.GetLogin(), login) {
		return fmt.Errorf("the token belongs to %q, not to github_login %q", user.GetLogin(), login)
	}
	return nil
}
