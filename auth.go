package main

import (
	"fmt"
	"time"

	"github.com/google/go-github/v94/github"
)

// GetClient - get github client instance
func GetClient(githubToken string) (*github.Client, error) {
	client, err := github.NewClient(github.WithAuthToken(githubToken), github.WithTimeout(30*time.Second))
	if err != nil {
		return nil, fmt.Errorf("new client: %w", err)
	}
	return client, nil
}
