// Package console calls the ArborDB console's API with a person's sign-in.
package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/arbordb-io/cli/internal/auth"
)

const (
	maxResponse = 8 << 20
	pageSize    = 100
)

// ErrUnauthenticated means the console does not accept the sign-in.
var ErrUnauthenticated = errors.New("the console did not accept the sign-in")

// Error is a refusal by the console.
type Error struct {
	Message string
	// Code is the console's reason, such as FORBIDDEN or BAD_USER_INPUT.
	Code string
	// Field is the input a BAD_USER_INPUT is about, when known.
	Field string
}

func (e *Error) Error() string { return e.Message }

// Tokens provides the sign-in for a request; see auth.Source.Token.
type Tokens interface {
	Token(ctx context.Context, rejected auth.Secret) (auth.Secret, error)
}

// Client is a console API client.
type Client struct {
	URL       string
	HTTP      *http.Client
	Tokens    Tokens
	UserAgent string
	// TeamID is the team every call acts in; empty is the person's own.
	TeamID string
}

// Team is a team the person belongs to.
type Team struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
	Kind string `json:"kind"`
	Role string `json:"role"`
}

// Me is the signed-in person.
type Me struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
	// Active is the team calls act in.
	Active *Team  `json:"tenant"`
	Teams  []Team `json:"availableTenants"`
}

// Environments and statuses the tool acts on.
const (
	EnvNonprod    = "NONPROD"
	StatusRunning = "provisioned"
	StatusFailed  = "failed"
)

// Instance is a database instance.
type Instance struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Status      string `json:"status"`
	Environment string `json:"environment"`
	Class       string `json:"instanceClass"`
	// Hostname is empty until the instance is running.
	Hostname string `json:"hostname"`
}

// Namespace is one namespace of an instance.
type Namespace struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Dims             int    `json:"dims"`
	RequireIsolation bool   `json:"requireIsolation"`
}

// Key describes an API key; the key itself is only ever in CreatedKey.
type Key struct {
	ID         string      `json:"id"`
	Status     string      `json:"status"`
	CreatedAt  time.Time   `json:"createdAt"`
	ExpiresAt  *time.Time  `json:"expiresAt"`
	Namespaces []Namespace `json:"namespaces"`
	// NamespaceIDs is empty for a key that reaches the whole instance.
	NamespaceIDs []string `json:"namespaceIds"`
}

// CreatedKey is a new API key with its secret, which the console shows once.
type CreatedKey struct {
	ID        string      `json:"id"`
	Secret    auth.Secret `json:"secret"`
	ExpiresAt *time.Time  `json:"expiresAt"`
}

// Me returns the signed-in person and their teams.
func (c *Client) Me(ctx context.Context) (Me, error) {
	var out struct{ Me Me }
	err := c.do(ctx, `query Me { me { id name email tenant { id name slug kind role } availableTenants { id name slug kind role } } }`, nil, &out)
	return out.Me, err
}

// Instances lists the team's instances.
func (c *Client) Instances(ctx context.Context) ([]Instance, error) {
	var out struct{ Instances []Instance }
	err := c.do(ctx, `query Instances { instances { id name slug status environment instanceClass hostname } }`, nil, &out)
	return out.Instances, err
}

type page[T any] struct {
	Edges    []struct{ Node T }
	PageInfo struct {
		HasMore    bool
		NextCursor string
	}
}

// Namespaces lists an instance's namespaces.
func (c *Client) Namespaces(ctx context.Context, instanceID string) ([]Namespace, error) {
	return list(ctx, func(after *string) (page[Namespace], error) {
		var out struct {
			Instance *struct{ Namespaces page[Namespace] }
		}
		err := c.do(ctx, `query Namespaces($id: String!, $first: Int, $after: String) { instance(id: $id) {
			namespaces(pagination: {first: $first, after: $after}) { edges { node { id name dims requireIsolation } } pageInfo { hasMore nextCursor } } } }`,
			map[string]any{"id": instanceID, "first": pageSize, "after": after}, &out)
		if err != nil || out.Instance == nil {
			return page[Namespace]{}, orMissing(err)
		}
		return out.Instance.Namespaces, nil
	})
}

// Keys lists an instance's API keys, never their secrets.
func (c *Client) Keys(ctx context.Context, instanceID string) ([]Key, error) {
	return list(ctx, func(after *string) (page[Key], error) {
		var out struct{ Instance *struct{ APIKeys page[Key] } }
		err := c.do(ctx, `query Keys($id: String!, $first: Int, $after: String) { instance(id: $id) {
			apiKeys(pagination: {first: $first, after: $after}) { edges { node { id status createdAt expiresAt namespaceIds namespaces { id name } } } pageInfo { hasMore nextCursor } } } }`,
			map[string]any{"id": instanceID, "first": pageSize, "after": after}, &out)
		if err != nil || out.Instance == nil {
			return page[Key]{}, orMissing(err)
		}
		return out.Instance.APIKeys, nil
	})
}

// CreateNamespace creates a namespace. Its settings can't be changed later.
func (c *Client) CreateNamespace(ctx context.Context, instanceID, name string, dims int, requireIsolation bool) (Namespace, error) {
	var out struct{ CreateNamespace Namespace }
	err := c.do(ctx, `mutation CreateNamespace($input: CreateNamespaceInput!) { createNamespace(input: $input) { id name dims requireIsolation } }`,
		map[string]any{"input": map[string]any{"instanceId": instanceID, "name": name, "dims": dims, "requireIsolation": requireIsolation}}, &out)
	return out.CreateNamespace, err
}

// CreateKey creates an API key for the named namespaces.
func (c *Client) CreateKey(ctx context.Context, instanceID string, namespaceIDs []string, expiresAt time.Time) (CreatedKey, error) {
	var out struct{ CreateAPIKey CreatedKey }
	err := c.do(ctx, `mutation CreateKey($id: String!, $namespaceIds: [String!], $expiresAt: DateTime) {
		createApiKey(instanceId: $id, namespaceIds: $namespaceIds, expiresAt: $expiresAt) { id secret expiresAt } }`,
		map[string]any{"id": instanceID, "namespaceIds": namespaceIDs, "expiresAt": expiresAt.UTC().Format(time.RFC3339)}, &out)
	if err == nil && (out.CreateAPIKey.Secret == "" || out.CreateAPIKey.ID == "") {
		return CreatedKey{}, errors.New("the console sent an incomplete answer")
	}
	return out.CreateAPIKey, err
}

// RevokeKey ends an API key.
func (c *Client) RevokeKey(ctx context.Context, instanceID, keyID string) error {
	var out struct{ RevokeAPIKey bool }
	err := c.do(ctx, `mutation RevokeKey($id: String!, $keyId: String!) { revokeApiKey(instanceId: $id, keyId: $keyId) }`,
		map[string]any{"id": instanceID, "keyId": keyID}, &out)
	if err == nil && !out.RevokeAPIKey {
		return errors.New("the console did not revoke the key")
	}
	return err
}

// maxPages stops a listing whose pages never end.
const maxPages = 1000

func list[T any](ctx context.Context, fetch func(after *string) (page[T], error)) ([]T, error) {
	all := []T{}
	var after *string
	for range maxPages {
		p, err := fetch(after)
		if err != nil {
			return nil, err
		}
		for _, e := range p.Edges {
			all = append(all, e.Node)
		}
		if !p.PageInfo.HasMore || p.PageInfo.NextCursor == "" {
			return all, nil
		}
		after = &p.PageInfo.NextCursor
	}
	return nil, errors.New("the console sent an endless list")
}

func orMissing(err error) error {
	if err != nil {
		return err
	}
	return &Error{Message: "instance not found", Code: "NOT_FOUND"}
}

// do sends one operation. A refused sign-in is renewed and tried once more: the console
// checks it before running anything, so nothing runs twice.
func (c *Client) do(ctx context.Context, query string, vars map[string]any, out any) error {
	token, err := c.Tokens.Token(ctx, "")
	if err != nil {
		return err
	}
	err = c.send(ctx, token, query, vars, out)
	if !errors.Is(err, ErrUnauthenticated) {
		return err
	}
	if token, err = c.Tokens.Token(ctx, token); err != nil {
		return err
	}
	return c.send(ctx, token, query, vars, out)
}

func (c *Client) send(ctx context.Context, token auth.Secret, query string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	if c.TeamID != "" {
		req.Header.Set("X-Tenant-Id", c.TeamID)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("the console can't be reached: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("the console can't be reached: %w", err)
	}

	var reply struct {
		Data   json.RawMessage
		Errors []struct {
			Message    string
			Extensions struct{ Code, Field string }
		}
	}
	jsonErr := json.Unmarshal(raw, &reply)
	if jsonErr == nil && len(reply.Errors) > 0 {
		e := reply.Errors[0]
		if e.Extensions.Code == "UNAUTHENTICATED" {
			return ErrUnauthenticated
		}
		return &Error{Message: e.Message, Code: e.Extensions.Code, Field: e.Extensions.Field}
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return ErrUnauthenticated
	case res.StatusCode/100 != 2:
		return fmt.Errorf("the console answered HTTP %d", res.StatusCode)
	case jsonErr != nil || len(reply.Data) == 0:
		return errors.New("the console sent an unreadable answer")
	}
	if err := json.Unmarshal(reply.Data, out); err != nil {
		return errors.New("the console sent an unreadable answer")
	}
	return nil
}
