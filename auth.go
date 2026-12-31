package main

import (
	"fmt"
	"net/http"
	"time"

	"github.com/google/go-github/v94/github"
)

// GetClient - get github client instance
func GetClient(githubToken string, transport http.RoundTripper) (*github.Client, error) {
	client, err := github.NewClient(github.WithAuthToken(githubToken), github.WithTransport(transport), github.WithTimeout(30*time.Second))
	if err != nil {
		return nil, fmt.Errorf("new client: %w", err)
	}
	return client, nil
}
