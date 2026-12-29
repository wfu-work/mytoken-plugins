package sidecar

import "context"

// OAuthPoolGroupReader is the optional oauth.pool-groups.v1 provider extension.
type OAuthPoolGroupReader interface {
	ListOAuthPoolGroups(context.Context) ([]OAuthPoolGroupSummary, error)
}

// OAuthPoolGroupSummary deliberately excludes account records and credentials.
type OAuthPoolGroupSummary struct {
	Tag          string `json:"tag"`
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	AccountCount int    `json:"account_count"`
	Tone         string `json:"tone,omitempty"`
}
