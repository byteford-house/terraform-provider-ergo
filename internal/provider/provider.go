package provider

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const (
	envEndpoint   = "ERGO_ENDPOINT"
	envAPIToken   = "ERGO_API_TOKEN"
	envIRCAddress = "ERGO_IRC_ADDRESS"
)

var _ provider.Provider = &ergoProvider{}

type ergoProvider struct {
	version string
	// httpClient is replaceable in tests; nil means a default client.
	httpClient *http.Client
}

type providerModel struct {
	Endpoint    types.String `tfsdk:"endpoint"`
	APIToken    types.String `tfsdk:"api_token"`
	IRCAddress  types.String `tfsdk:"irc_address"`
	IRCInsecure types.Bool   `tfsdk:"irc_insecure_skip_verify"`
}

// New returns a provider factory for the given build version.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &ergoProvider{version: version}
	}
}

func (p *ergoProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "ergo"
	resp.Version = p.version
}

func (p *ergoProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manage accounts and channels of an Ergo IRC server. Accounts go through the Ergo HTTP API (`api.enabled: true` in the Ergo config); channels are registered over IRC, which the API cannot do. Needs Ergo v2.19.3 or later.",
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				Description: "Base URL of the Ergo HTTP API, for example `https://irc.example.com`; the routes are `<endpoint>/v1/...`. May also be set with the " + envEndpoint + " environment variable.",
				Optional:    true,
			},
			"api_token": schema.StringAttribute{
				Description: "A bearer token from `api.bearer-tokens` of the Ergo config. May also be set with the " + envAPIToken + " environment variable.",
				Optional:    true,
				Sensitive:   true,
			},
			"irc_address": schema.StringAttribute{
				Description: "`host:port` of a TLS listener of the Ergo server, for example `irc.example.com:6697`. Only the `ergo_channel` resource needs it: it logs in over IRC as the channel founder. May also be set with the " + envIRCAddress + " environment variable.",
				Optional:    true,
			},
			"irc_insecure_skip_verify": schema.BoolAttribute{
				Description: "Do not check the TLS certificate of the IRC listener. For tests against a throwaway server with a self-signed certificate only; never set it for a real server.",
				Optional:    true,
			},
		},
	}
}

func (p *ergoProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	endpoint := p.setting(resp, "endpoint", cfg.Endpoint, envEndpoint)
	// A token read from a file or a variable often ends in a newline, which
	// would make every request fail with an unreadable header error.
	token := strings.TrimSpace(p.setting(resp, "api_token", cfg.APIToken, envAPIToken))
	if resp.Diagnostics.HasError() {
		return
	}

	base, err := apiURL(endpoint)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"), "Invalid Ergo endpoint", err.Error())
		return
	}

	httpClient := p.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: requestTimeout}
	}

	// Only non-secret values are logged.
	tflog.Debug(ctx, "configured the Ergo API client", map[string]any{"endpoint": base})
	c := newAPIClient(httpClient, base, token)
	c.irc = p.ircSettings(resp, cfg)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.DataSourceData = c
	resp.ResourceData = c
}

// ircSettings reads irc_address and irc_insecure_skip_verify. The address is
// optional (ergo_account does not need it): without it the result is nil and
// ergo_channel says what is missing when it is used.
func (p *ergoProvider) ircSettings(resp *provider.ConfigureResponse, cfg providerModel) *ircConfig {
	if cfg.IRCAddress.IsUnknown() || cfg.IRCInsecure.IsUnknown() {
		resp.Diagnostics.AddError("Unknown Ergo IRC setting",
			"irc_address and irc_insecure_skip_verify are not known until apply, so the provider cannot connect. Set them to static values or use the "+envIRCAddress+" environment variable.")
		return nil
	}
	address := cfg.IRCAddress.ValueString()
	if cfg.IRCAddress.IsNull() {
		address = os.Getenv(envIRCAddress)
	}
	if strings.TrimSpace(address) == "" {
		return nil
	}
	address, err := ircAddress(address)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("irc_address"), "Invalid Ergo IRC address", err.Error())
		return nil
	}
	return &ircConfig{address: address, insecureSkipVerify: cfg.IRCInsecure.ValueBool()}
}

// setting returns the configured value or the environment fallback and adds
// an attribute error when neither is usable. An unknown value is an error: the
// provider cannot authenticate before it is known.
func (p *ergoProvider) setting(resp *provider.ConfigureResponse, name string, v types.String, env string) string {
	if v.IsUnknown() {
		resp.Diagnostics.AddAttributeError(path.Root(name), "Unknown Ergo "+name,
			"The "+name+" is not known until apply, so the provider cannot connect. Set it to a static value or use the "+env+" environment variable.")
		return ""
	}
	val := v.ValueString()
	if v.IsNull() {
		val = os.Getenv(env)
	}
	if strings.TrimSpace(val) == "" {
		resp.Diagnostics.AddAttributeError(path.Root(name), "Missing Ergo "+name,
			"Set the "+name+" attribute in the provider block or the "+env+" environment variable.")
	}
	return val
}

func (p *ergoProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{NewAccountResource, NewChannelResource}
}

func (p *ergoProvider) DataSources(context.Context) []func() datasource.DataSource {
	return nil
}
