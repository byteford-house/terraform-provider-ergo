package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const (
	requestTimeout = 30 * time.Second
	maxErrorLen    = 200
	maxBodyLen     = 1 << 20
)

// Routes of the Ergo HTTP API (irc/api.go at v2.19.3). All are POST with a
// JSON body and a bearer token.
const (
	routeSaregister     = "/v1/saregister"
	routePasswd         = "/v1/ns/passwd"
	routeSaget          = "/v1/ns/saget"
	routeSaset          = "/v1/ns/saset"
	routeAccountDetails = "/v1/account_details"
	routeList           = "/v1/list"
)

// Error codes of the API that the provider acts on.
const (
	codeAccountExists       = "ACCOUNT_EXISTS"
	codeAccountDoesNotExist = "ACCOUNT_DOES_NOT_EXIST"
	codeAccountUnverified   = "ACCOUNT_UNVERIFIED"
)

// errAccountNotFound is returned when the server says the account is not there.
var errAccountNotFound = errors.New("the account does not exist")

// scrub removes the given secrets (and their JSON-escaped form, which is how a
// server that echoes a request body would show them) from s. It is applied to
// everything that can reach a diagnostic or a log line.
func scrub(s string, secrets ...string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		s = strings.ReplaceAll(s, secret, "[redacted]")
		if enc, err := json.Marshal(secret); err == nil && len(enc) > 2 {
			s = strings.ReplaceAll(s, string(enc[1:len(enc)-1]), "[redacted]")
		}
	}
	return s
}

// apiURL checks the configured endpoint (the base URL of the Ergo HTTP API;
// the routes are <endpoint>/v1/...) and returns it without a trailing slash.
// http:// is accepted: the API is plain HTTP and TLS, if any, comes from a
// proxy in front of it.
func apiURL(endpoint string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "", errors.New("endpoint is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("endpoint must start with http:// or https://")
	}
	if u.Host == "" {
		return "", errors.New("endpoint has no host")
	}
	if u.User != nil {
		return "", errors.New("endpoint must not contain credentials; use the api_token attribute")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("endpoint must not contain a query or fragment")
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

// apiClient talks to the Ergo HTTP API.
type apiClient struct {
	base  string
	token string
	hc    *http.Client

	// irc is how to reach the IRC side of the server, for the resources that
	// talk IRC (ergo_channel); nil when the provider has no irc_address.
	irc *ircConfig
}

func newAPIClient(hc *http.Client, base, token string) *apiClient {
	c := *hc
	// A redirect (for example http to https at a proxy) would be followed as a
	// GET without the body; report it instead, with a hint.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &apiClient{base: base, token: token, hc: &c}
}

// apiResponse is the union of the answers of the routes the provider uses.
type apiResponse struct {
	Success      bool   `json:"success"`
	Error        string `json:"error"`
	ErrorCode    string `json:"errorCode"`
	AccountName  string `json:"accountName"`
	Email        string `json:"email"`
	RegisteredAt string `json:"registeredAt"`
	AlwaysOn     string `json:"alwaysOn"`
	AutoAway     string `json:"autoAway"`
	ReplayJoins  string `json:"replayJoins"`

	// Channels is the answer of /v1/list.
	Channels []apiChannel `json:"channels"`
}

// apiChannel is one channel of the /v1/list answer (apiChannelData in
// irc/api.go at v2.19.3; the fields the provider does not use are left out).
type apiChannel struct {
	Name         string `json:"name"`
	Registered   bool   `json:"registered"`
	Owner        string `json:"owner"`
	RegisteredAt string `json:"registeredAt"`
}

// apiError is an answer with success false. Its message is already scrubbed.
type apiError struct {
	route   string
	code    string
	message string
}

func (e *apiError) Error() string {
	s := "POST " + e.route + ": "
	switch {
	case e.code != "":
		s += e.code
	default:
		s += "the server reported a failure"
	}
	if e.message != "" {
		s += ": " + e.message
	}
	return s
}

// hasCode reports whether err is an API answer with one of the error codes.
func hasCode(err error, codes ...string) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	for _, c := range codes {
		if ae.code == c {
			return true
		}
	}
	return false
}

func truncate(s string) string {
	if len(s) > maxErrorLen {
		return s[:maxErrorLen] + "..."
	}
	return s
}

// post sends one request. A transport problem, an HTTP status other than 200
// or an unreadable body is a plain error; an answer with success false is an
// *apiError (and the decoded answer is returned with it). Nothing that reaches
// an error or a log line holds the token or the extra secrets.
func (c *apiClient) post(ctx context.Context, route string, in any, secrets ...string) (*apiResponse, error) {
	secrets = append([]string{c.token}, secrets...)
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("POST %s: encoding the request: %s", route, scrub(err.Error(), secrets...))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+route, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("POST %s: %s", route, scrub(err.Error(), secrets...))
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	// Only the route and the status are logged, never a header or a body.
	tflog.Debug(ctx, "Ergo API request", map[string]any{"route": route})
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %s", route, scrub(err.Error(), secrets...))
	}
	defer resp.Body.Close()
	tflog.Debug(ctx, "Ergo API response", map[string]any{"route": route, "status": resp.StatusCode})

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyLen))
	if err != nil {
		return nil, fmt.Errorf("POST %s: reading the answer: %s", route, scrub(err.Error(), secrets...))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST %s: %s", route, scrub(describeStatus(resp.StatusCode, body), secrets...))
	}
	var out apiResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("POST %s: the answer is not the JSON of the Ergo API (is the endpoint the API listener?): %s",
			route, scrub(err.Error(), secrets...))
	}
	if !out.Success {
		return &out, &apiError{route: route, code: out.ErrorCode, message: truncate(scrub(out.Error, secrets...))}
	}
	return &out, nil
}

// describeStatus explains an HTTP status other than 200.
func describeStatus(status int, body []byte) string {
	msg := fmt.Sprintf("HTTP %d", status)
	switch {
	case status == http.StatusUnauthorized:
		msg += " Unauthorized: the api_token is not one of api.bearer-tokens of the Ergo config, or api.enabled is false"
	case status == http.StatusNotFound:
		msg += ": the server has no such route; the account routes need Ergo v2.19.3 or later"
	case status >= 300 && status < 400:
		msg += ": the endpoint redirects; use the URL it redirects to (for example https://) as the endpoint"
	default:
		if text := strings.TrimSpace(string(body)); text != "" {
			msg += ": " + truncate(text)
		}
	}
	return msg
}

// accountSettings are the settings that /v1/ns/saget returns and
// /v1/ns/saset takes.
type accountSettings struct {
	AlwaysOn    string `json:"alwaysOn"`
	AutoAway    string `json:"autoAway"`
	Email       string `json:"email"`
	ReplayJoins string `json:"replayJoins"`
}

// accountDetails is what /v1/account_details returns.
type accountDetails struct {
	Name         string
	RegisteredAt string
}

type accountBody struct {
	AccountName string `json:"accountName"`
}

type passphraseBody struct {
	AccountName string `json:"accountName"`
	Passphrase  string `json:"passphrase"`
}

type sasetBody struct {
	AccountName string `json:"accountName"`
	AlwaysOn    string `json:"alwaysOn"`
	AutoAway    string `json:"autoAway"`
	Email       string `json:"email"`
	ReplayJoins string `json:"replayJoins"`
}

// register creates the account (POST /v1/saregister).
func (c *apiClient) register(ctx context.Context, name, password string) error {
	_, err := c.post(ctx, routeSaregister, passphraseBody{AccountName: name, Passphrase: password}, password)
	return err
}

// setPassword changes the password of an existing account (POST /v1/ns/passwd).
func (c *apiClient) setPassword(ctx context.Context, name, password string) error {
	_, err := c.post(ctx, routePasswd, passphraseBody{AccountName: name, Passphrase: password}, password)
	if hasCode(err, codeAccountDoesNotExist) {
		return errAccountNotFound
	}
	return err
}

// setSettings sets all four settings (POST /v1/ns/saset).
func (c *apiClient) setSettings(ctx context.Context, name string, s accountSettings) error {
	body := sasetBody{AccountName: name, AlwaysOn: s.AlwaysOn, AutoAway: s.AutoAway, Email: s.Email, ReplayJoins: s.ReplayJoins}
	_, err := c.post(ctx, routeSaset, body)
	if hasCode(err, codeAccountDoesNotExist, codeAccountUnverified) {
		return errAccountNotFound
	}
	return err
}

// getSettings reads the settings (POST /v1/ns/saget).
func (c *apiClient) getSettings(ctx context.Context, name string) (accountSettings, error) {
	out, err := c.post(ctx, routeSaget, accountBody{AccountName: name})
	if hasCode(err, codeAccountDoesNotExist, codeAccountUnverified) {
		return accountSettings{}, errAccountNotFound
	}
	if err != nil {
		return accountSettings{}, err
	}
	return accountSettings{AlwaysOn: out.AlwaysOn, AutoAway: out.AutoAway, Email: out.Email, ReplayJoins: out.ReplayJoins}, nil
}

// details reads the account (POST /v1/account_details). For an account that
// does not exist, is unverified or is suspended Ergo answers success false
// with no error code at all; that and ACCOUNT_DOES_NOT_EXIST both mean "not
// there" (errAccountNotFound).
func (c *apiClient) details(ctx context.Context, name string) (accountDetails, error) {
	out, err := c.post(ctx, routeAccountDetails, accountBody{AccountName: name})
	if hasCode(err, "", codeAccountDoesNotExist) {
		return accountDetails{}, errAccountNotFound
	}
	if err != nil {
		return accountDetails{}, err
	}
	return accountDetails{Name: out.AccountName, RegisteredAt: out.RegisteredAt}, nil
}

// channelInfo is what /v1/list says about one channel.
type channelInfo struct {
	Registered   bool
	Owner        string
	RegisteredAt string
}

// channel looks the channel up in the channel list (POST /v1/list). found is
// false when the server does not know the channel at all. Names are compared
// case-insensitively: Ergo's default casemapping is ASCII.
func (c *apiClient) channel(ctx context.Context, name string) (info channelInfo, found bool, err error) {
	out, err := c.post(ctx, routeList, struct{}{})
	if err != nil {
		return channelInfo{}, false, err
	}
	for _, ch := range out.Channels {
		if strings.EqualFold(ch.Name, name) {
			return channelInfo{Registered: ch.Registered, Owner: ch.Owner, RegisteredAt: ch.RegisteredAt}, true, nil
		}
	}
	return channelInfo{}, false, nil
}
