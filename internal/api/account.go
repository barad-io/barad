package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/barad-io/barad/wire"
	jinn "usejinn.com/go"
)

// The account's routes: source control, billing, credentials, and terminal access.

// Identity is who sessions' commits are by, as the web app previews it: the
// author is you, or Barad; the committer is the author, unless the
// identities are separate, when it is the other.
func Identity(s wire.GitSettings) (author, committer string) {
	you := "not set"
	if s.UserName != "" && s.HumanEmail != "" {
		you = fmt.Sprintf("%s <%s>", s.UserName, s.HumanEmail)
	}
	author, other := you, "Barad"
	if s.BaradIsAuthor {
		author, other = "Barad", you
	}
	if s.SeparateIdentities {
		return author, other
	}
	return author, author
}

// Connections are Git sources ("git-sources"): rename, list their sessions, and remove.

func (c *Client) RenameConnection(ctx context.Context, resourceID, name string) error {
	return c.Do(ctx, http.MethodPatch, "/account/git-sources/"+escape(resourceID), map[string]string{"name": name}, nil)
}

func (c *Client) RemoveConnection(ctx context.Context, resourceID string) error {
	return c.Do(ctx, http.MethodDelete, "/account/git-sources/"+escape(resourceID), nil, nil)
}

// ConnectionUsers is the sessions using a connection.
func (c *Client) ConnectionUsers(ctx context.Context, resourceID string) ([]wire.ResourceDependency, error) {
	var out struct {
		Sessions []wire.ResourceDependency `json:"sessions"`
	}
	err := c.Do(ctx, http.MethodGet, "/account/git-sources/"+escape(resourceID)+"/dependencies", nil, &out)
	return out.Sessions, err
}

// GitSources is the account's connected GitHub accounts and organizations.
func (c *Client) GitSources(ctx context.Context) ([]wire.AccountResource, error) {
	var out struct {
		Sources []wire.AccountResource `json:"sources"`
	}
	err := c.Do(ctx, http.MethodGet, "/account/git-sources", nil, &out)
	return out.Sources, err
}

// SourceRepositories is the repositories one Git source reaches.
func (c *Client) SourceRepositories(ctx context.Context, sourceID string) ([]wire.GitHubRepository, error) {
	var out struct {
		Repositories []wire.GitHubRepository `json:"repositories"`
	}
	err := c.Do(ctx, http.MethodGet, "/account/git-sources/"+escape(sourceID)+"/repositories", nil, &out)
	return out.Repositories, err
}

func (c *Client) GitHub(ctx context.Context) (*wire.GitHubAccount, error) {
	var out wire.GitHubAccount
	err := c.Do(ctx, http.MethodGet, "/account/github", nil, &out)
	return &out, err
}

// GitHubSignIn is the GitHub page that signs the account in.
func (c *Client) GitHubSignIn(ctx context.Context) (*wire.GitHubLink, error) {
	var out wire.GitHubLink
	err := c.Do(ctx, http.MethodPost, "/account/github/sign-in", map[string]any{}, &out)
	return &out, err
}

// GitHubInstall is the GitHub page that installs the app on another
// account or organization.
func (c *Client) GitHubInstall(ctx context.Context) (*wire.GitHubLink, error) {
	var out wire.GitHubLink
	err := c.Do(ctx, http.MethodPost, "/account/git-sources/github/install", map[string]any{}, &out)
	return &out, err
}

// ConnectInstallation connects an installation you can reach as a Git source.
func (c *Client) ConnectInstallation(ctx context.Context, installationID int64) (*wire.AccountResource, error) {
	var out wire.AccountResource
	err := c.Do(ctx, http.MethodPost, fmt.Sprintf("/account/github/installations/%d", installationID), map[string]any{}, &out)
	return &out, err
}

// GitHubSignOut forgets the GitHub sign-in. Sources stay connected, but
// their repositories are out of reach until you sign in again.
func (c *Client) GitHubSignOut(ctx context.Context) error {
	return c.Do(ctx, http.MethodDelete, "/account/github", nil, nil)
}

func (c *Client) GitSettings(ctx context.Context) (*wire.GitSettings, error) {
	var out wire.GitSettings
	err := c.Do(ctx, http.MethodGet, "/account/git-settings", nil, &out)
	return &out, err
}

func (c *Client) PutGitSettings(ctx context.Context, in wire.GitSettings) (*wire.GitSettings, error) {
	var out wire.GitSettings
	err := c.Do(ctx, http.MethodPut, "/account/git-settings", in, &out)
	return &out, err
}

// Billing is the account's credit balance and terms.
func (c *Client) Billing(ctx context.Context) (*wire.BillingAccount, error) {
	var out wire.BillingAccount
	err := c.Do(ctx, http.MethodGet, "/account/billing", nil, &out)
	return &out, err
}

// AcceptTerms accepts the terms at version.
func (c *Client) AcceptTerms(ctx context.Context, version string) error {
	return c.Do(ctx, http.MethodPost, "/account/billing/terms", map[string]string{"version": version}, nil)
}

// Checkout starts buying credits: it returns the payment page.
func (c *Client) Checkout(ctx context.Context, requestID string, cents int64, termsVersion string) (*wire.Checkout, error) {
	var out wire.Checkout
	err := c.Do(ctx, http.MethodPost, "/account/billing/checkout", map[string]any{
		"request_id": requestID, "amount_usd_cents": cents, "terms_version": termsVersion, "immediate_service_requested": true,
	}, &out)
	return &out, err
}

// BillingHistory is a page of the balance's history, newest first.
func (c *Client) BillingHistory(ctx context.Context, cursor string) (*wire.BillingHistory, error) {
	path := "/account/billing/history"
	if cursor != "" {
		path += "?cursor=" + url.QueryEscape(cursor)
	}
	var out wire.BillingHistory
	err := c.Do(ctx, http.MethodGet, path, nil, &out)
	return &out, err
}

// ChangePassword changes the account's password, at Cognito, with this
// sign-in's access token.
func (c *Client) ChangePassword(ctx context.Context, previous, proposed string) error {
	token, err := c.accessToken(ctx, false)
	if err != nil {
		return err
	}
	c.mu.Lock()
	endpoint := c.tokens.CognitoURL
	c.mu.Unlock()
	err = c.cognito(ctx, endpoint, "ChangePassword", map[string]string{"AccessToken": token, "PreviousPassword": previous, "ProposedPassword": proposed}, nil)
	var ce *CognitoError
	if errors.As(err, &ce) && ce.Type == "NotAuthorizedException" {
		return errors.New("the current password is not right")
	}
	return err
}

// PipeTicket is a single-use ticket for an E2E encrypted pipe ("terminal", "files", or "tunnel")
// over Jinn's blind /pipe relay.
type PipeTicket struct {
	Ticket        string `json:"ticket"`
	RelayURL      string `json:"relay_url"`
	HostPublicKey string `json:"host_pubkey"`
	Run           string `json:"run"`
}

// DialPipe generates an ephemeral P-256 keypair, mints a single-use E2E ticket
// via POST /sessions/{id}/{kind}, verifies the VM's Ed25519 ServerHello, and
// returns the encrypted pipe.
func (c *Client) DialPipe(ctx context.Context, sessionID, kind string, extra map[string]any) (*jinn.E2EPipe, error) {
	priv, pub, err := jinn.NewE2EKeyPair()
	if err != nil {
		return nil, err
	}
	body := map[string]any{"client_pubkey": pub}
	for k, v := range extra {
		body[k] = v
	}
	var ticket PipeTicket
	if err := c.Do(ctx, http.MethodPost, "/sessions/"+escape(sessionID)+"/"+kind, body, &ticket); err != nil {
		return nil, err
	}
	return jinn.DialE2E(ctx, ticket.RelayURL, kind, ticket.Run, ticket.Ticket, ticket.HostPublicKey, priv)
}

// Activity keeps an awake session awake while you type, in its terminal or
// a message to it: Barad cannot see either until it is sent. It sleeps ten
// minutes after the last.
func (c *Client) Activity(ctx context.Context, sessionID string) error {
	return c.Do(ctx, http.MethodPost, "/sessions/"+escape(sessionID)+"/activity", map[string]any{}, nil)
}
