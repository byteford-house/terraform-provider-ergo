package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func ptr(s string) *string { return &s }

func configure(t *testing.T, endpoint, token *string) provider.ConfigureResponse {
	t.Helper()
	ctx := context.Background()
	p := &ergoProvider{version: "test"}
	var sresp provider.SchemaResponse
	p.Schema(ctx, provider.SchemaRequest{}, &sresp)
	val := func(s *string) tftypes.Value {
		if s == nil {
			return tftypes.NewValue(tftypes.String, nil)
		}
		return tftypes.NewValue(tftypes.String, *s)
	}
	cfg := tfsdk.Config{
		Schema: sresp.Schema,
		Raw: tftypes.NewValue(sresp.Schema.Type().TerraformType(ctx).(tftypes.Object), map[string]tftypes.Value{
			"endpoint": val(endpoint), "api_token": val(token),
		}),
	}
	var resp provider.ConfigureResponse
	p.Configure(ctx, provider.ConfigureRequest{Config: cfg}, &resp)
	return resp
}

func diagText(resp provider.ConfigureResponse) string {
	var parts []string
	for _, d := range resp.Diagnostics {
		parts = append(parts, d.Summary()+": "+d.Detail())
	}
	return strings.Join(parts, "\n")
}

func TestProviderSchemaMarksTheTokenSensitive(t *testing.T) {
	var sresp provider.SchemaResponse
	(&ergoProvider{}).Schema(context.Background(), provider.SchemaRequest{}, &sresp)
	if diags := sresp.Schema.ValidateImplementation(context.Background()); diags.HasError() {
		t.Fatalf("invalid schema: %v", diags)
	}
	for name, a := range sresp.Schema.Attributes {
		if want := name == "api_token"; a.IsSensitive() != want {
			t.Errorf("%s: sensitive = %v, want %v", name, a.IsSensitive(), want)
		}
	}
}

func TestConfigureFromAttributes(t *testing.T) {
	t.Setenv(envEndpoint, "")
	t.Setenv(envAPIToken, "")
	resp := configure(t, ptr("http://127.0.0.1:8089/"), ptr(" "+testToken+"\n"))
	if resp.Diagnostics.HasError() {
		t.Fatal(diagText(resp))
	}
	c, ok := resp.ResourceData.(*apiClient)
	if !ok {
		t.Fatalf("ResourceData is %T, want *apiClient", resp.ResourceData)
	}
	eq(t, "base URL", c.base, "http://127.0.0.1:8089")
	eq(t, "token (whitespace trimmed)", c.token, testToken)
}

func TestConfigureFromEnvironment(t *testing.T) {
	t.Setenv(envEndpoint, "https://irc.example.com")
	t.Setenv(envAPIToken, testToken)
	resp := configure(t, nil, nil)
	if resp.Diagnostics.HasError() {
		t.Fatal(diagText(resp))
	}
	c := resp.ResourceData.(*apiClient)
	eq(t, "base URL", c.base, "https://irc.example.com")
	eq(t, "token", c.token, testToken)

	// An attribute wins over the environment.
	resp = configure(t, ptr("http://127.0.0.1:1"), nil)
	eq(t, "base URL from the attribute", resp.ResourceData.(*apiClient).base, "http://127.0.0.1:1")
}

func TestConfigureReportsWhatIsMissing(t *testing.T) {
	t.Setenv(envEndpoint, "")
	t.Setenv(envAPIToken, "")

	text := diagText(configure(t, nil, ptr(testToken)))
	if !strings.Contains(text, envEndpoint) {
		t.Errorf("no endpoint: the diagnostic does not name %s: %s", envEndpoint, text)
	}
	text = diagText(configure(t, ptr("https://irc.example.com"), nil))
	if !strings.Contains(text, envAPIToken) {
		t.Errorf("no token: the diagnostic does not name %s: %s", envAPIToken, text)
	}
	resp := configure(t, ptr("https://irc.example.com"), ptr("  "))
	if !resp.Diagnostics.HasError() {
		t.Error("a blank token must be an error")
	}
	if resp.ResourceData != nil {
		t.Error("a failed configuration must not hand out a client")
	}
}

func TestConfigureRefusesABadEndpointWithoutLeakingTheToken(t *testing.T) {
	t.Setenv(envEndpoint, "")
	t.Setenv(envAPIToken, "")
	for _, endpoint := range []string{
		"irc.example.com",
		"ftp://irc.example.com",
		"https://",
		"https://user:" + testToken + "@irc.example.com",
		"https://irc.example.com/?token=" + testToken,
	} {
		resp := configure(t, ptr(endpoint), ptr(testToken))
		if !resp.Diagnostics.HasError() {
			t.Errorf("endpoint %q must be refused", endpoint)
			continue
		}
		if text := diagText(resp); strings.Contains(text, testToken) {
			t.Errorf("the diagnostic for %q contains the token: %s", endpoint, text)
		}
	}
}

func TestAPIURL(t *testing.T) {
	for _, tc := range [][2]string{
		{"http://127.0.0.1:8089", "http://127.0.0.1:8089"},
		{"https://irc.example.com/", "https://irc.example.com"},
		{" https://irc.example.com/api/ ", "https://irc.example.com/api"},
	} {
		got, err := apiURL(tc[0])
		if err != nil || got != tc[1] {
			t.Errorf("apiURL(%q) = %q, %v; want %q", tc[0], got, err, tc[1])
		}
	}
}

// The provider hands out a client that really sends the token: a resource
// configured from it works against the fake server, which checks the header.
func TestConfiguredClientAuthenticates(t *testing.T) {
	f := newFakeErgo(t)
	resp := configure(t, ptr(f.srv.URL), ptr(testToken))
	if resp.Diagnostics.HasError() {
		t.Fatal(diagText(resp))
	}
	h := newHarness(t, context.Background(), resp.ResourceData.(*apiClient))
	h.mustCreate(h.plan("alice", testPassword, nil))
	if f.get("alice") == nil {
		t.Error("the account was not registered")
	}

	bad := configure(t, ptr(f.srv.URL), ptr("not-"+testToken))
	hBad := newHarness(t, context.Background(), bad.ResourceData.(*apiClient))
	_, errs := hBad.create(hBad.plan("bob", testPassword, nil))
	if !strings.Contains(errs, "401") || !strings.Contains(errs, "api.bearer-tokens") {
		t.Errorf("a wrong token must give a 401 with a hint: %s", errs)
	}
	if f.get("bob") != nil {
		t.Error("an unauthorized request registered an account")
	}
}
