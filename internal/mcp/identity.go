package mcp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/config"
)

// Who made an MCP write (CONTRACT §2.2.3).
//
// The answer comes from the HTTP request, never from a tool argument: a model
// fills in the arguments, so a name in one proves nothing. A person is named by
// their own signed token, checked here. An agent has no token, so the gateway
// names it, and is believed only beside the gateway's own bearer token.
const (
	// headerAssertion carries the signed-in person's raw JWT.
	headerAssertion = "X-JWT-Assertion"
	// headerAgent carries the agent name the gateway read from its API key.
	headerAgent = "X-Agw-Agent"

	// The decided_by / finding_events.actor values this surface writes. The
	// "mcp:" prefix is what keeps them from passing as a decide recipe.
	actorUnidentified = "mcp:unidentified"
	actorPersonPrefix = "mcp:person:" // + <sub>[:<email or username>]
	actorAgentPrefix  = "mcp:agent:"  // + <name>

	// Bounds that keep a whole actor under the audit endpoint's 256-character cut.
	maxSubjectLen = 100
	maxNameRunes  = 120

	jwksTimeout = 10 * time.Second
)

// errIdentityRefused is what a caller is told when it presented an identity
// that did not check out. The cause goes to the log only.
var errIdentityRefused = errors.New("the caller's identity could not be verified, so nothing was changed. " +
	"Sign in again (or try later if the sign-in service is down)")

// identityResolver turns a request's headers into the actor a write is
// attributed to. A nil resolver has nothing configured: everyone is
// unidentified.
type identityResolver struct {
	verifier     *oidc.IDTokenVerifier // nil: people are not identified
	audiences    []string
	gatewayToken string // "": agents are not identified
}

// newIdentityResolver builds the resolver. It makes no network call: the key
// set is fetched when the first token arrives, then cached, and fetched again
// only for a key id it doesn't know.
func newIdentityResolver(cfg *config.Config) *identityResolver {
	r := &identityResolver{audiences: cfg.MCPJWTAudiences, gatewayToken: cfg.MCPGatewayToken}
	if cfg.MCPJWTIssuer != "" {
		ctx := oidc.ClientContext(context.Background(), &http.Client{Timeout: jwksTimeout})
		r.verifier = oidc.NewVerifier(cfg.MCPJWTIssuer, oidc.NewRemoteKeySet(ctx, cfg.MCPJWTJWKSURL), &oidc.Config{
			SupportedSigningAlgs: []string{oidc.ES256},
			// The library compares one client id; actor() checks the list.
			SkipClientIDCheck: true,
		})
	}
	return r
}

// actor names who is calling. An identity that is absent, or of a kind this
// server isn't configured to check, is actorUnidentified. One that is present
// and fails its check is an error, never a downgrade to unidentified.
func (r *identityResolver) actor(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
	if r == nil || req.Extra == nil { // stdio has no headers
		return actorUnidentified, nil
	}
	assertions := req.Extra.Header.Values(headerAssertion)
	agents := req.Extra.Header.Values(headerAgent)
	if r.verifier == nil {
		assertions = nil
	}
	if r.gatewayToken == "" {
		agents = nil
	}

	switch {
	case len(assertions)+len(agents) == 0:
		return actorUnidentified, nil
	case len(assertions)+len(agents) > 1:
		return "", errors.New("more than one identity on the request")
	case len(assertions) == 1:
		return r.person(ctx, assertions[0])
	default:
		return r.agent(req.Extra.Header.Get("Authorization"), agents[0])
	}
}

func (r *identityResolver) person(ctx context.Context, raw string) (string, error) {
	// Signature, algorithm, issuer and expiry.
	tok, err := r.verifier.Verify(ctx, raw)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(tok.Audience, func(a string) bool { return slices.Contains(r.audiences, a) }) {
		return "", fmt.Errorf("token audience %q is not accepted", tok.Audience)
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Username      string `json:"preferred_username"`
	}
	if err := tok.Claims(&claims); err != nil {
		return "", fmt.Errorf("read token claims: %w", err)
	}
	// Escaped, so the first ":" after the prefix always ends the id.
	sub := url.QueryEscape(tok.Subject)
	if sub == "" || len(sub) > maxSubjectLen {
		return "", errors.New("token has no usable subject")
	}
	// The name is for reading; sub is who it was. An unverified email is only
	// what somebody typed, so it is not used.
	name := cleanName(claims.Username)
	if email := cleanName(claims.Email); email != "" && claims.EmailVerified {
		name = email
	}
	if name == "" {
		return actorPersonPrefix + sub, nil
	}
	return actorPersonPrefix + sub + ":" + name, nil
}

func (r *identityResolver) agent(authorization, name string) (string, error) {
	if !tokenMatches(sha256.Sum256([]byte(r.gatewayToken)), authorization) {
		return "", errors.New("agent name without the gateway's token")
	}
	if name = cleanName(name); name == "" {
		return "", errors.New("empty agent name")
	}
	return actorAgentPrefix + name, nil
}

// cleanName drops what could make a stored name read as something else
// (control and text-direction characters) and bounds its length.
func cleanName(s string) string {
	s = strings.TrimSpace(strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) {
			return -1
		}
		return c
	}, s))
	if r := []rune(s); len(r) > maxNameRunes {
		s = string(r[:maxNameRunes])
	}
	return s
}

// writeActor is the gate of the two write tools: the actor to record, or the
// tool error that refuses the call.
func (h *ToolHandlers) writeActor(ctx context.Context, req *mcp.CallToolRequest) (string, *mcp.CallToolResult) {
	by, err := h.identity.actor(ctx, req)
	if err != nil {
		h.logger.Warn("mcp write refused: caller identity not verified", "tool", req.Params.Name, "error", err)
		return "", errorResult(errIdentityRefused.Error())
	}
	return by, nil
}
