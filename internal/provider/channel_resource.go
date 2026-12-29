package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &channelResource{}
	_ resource.ResourceWithConfigure   = &channelResource{}
	_ resource.ResourceWithImportState = &channelResource{}
)

// NewChannelResource returns the ergo_channel resource.
func NewChannelResource() resource.Resource { return &channelResource{} }

type channelResource struct {
	client *apiClient
}

type channelModel struct {
	ID              types.String `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	Founder         types.String `tfsdk:"founder"`
	FounderPassword types.String `tfsdk:"founder_password"`
	Modes           types.String `tfsdk:"modes"`
	AccountModes    types.Map    `tfsdk:"account_modes"`
	RegisteredAt    types.String `tfsdk:"registered_at"`
}

// channelWant is what the configuration asks for. A nil modes or a nil
// accountModes means "not managed": the server's value is left alone. An empty,
// non-nil accountModes removes every persistent mode but the founder's.
type channelWant struct {
	modes        *string
	accountModes map[string]string
}

func wantOf(ctx context.Context, modes types.String, accountModes types.Map) (channelWant, diag.Diagnostics) {
	var w channelWant
	var diags diag.Diagnostics
	if !modes.IsNull() && !modes.IsUnknown() {
		s := modes.ValueString()
		w.modes = &s
	}
	if !accountModes.IsNull() && !accountModes.IsUnknown() {
		w.accountModes = map[string]string{}
		diags.Append(accountModes.ElementsAs(ctx, &w.accountModes, false)...)
	}
	return w, diags
}

func (r *channelResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_channel"
}

func (r *channelResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A registered channel of an Ergo IRC server (the ChanServ registration of `CS REGISTER`). " +
			"The Ergo HTTP API has no channel route, so the resource logs in over IRC (TLS, SASL PLAIN) as the founder account and talks to ChanServ: it needs the provider's `irc_address`. " +
			"Needs Ergo v2.19.3 or later. The founder's password is only used to log in; it is kept in the Terraform state (sensitive).",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The channel name. Use it to import: `terraform import ergo_channel.x <name>`.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Description:   "The channel name, starting with `#`. Changing it replaces the resource (a new channel is registered and the old one is unregistered).",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					stringvalidator.RegexMatches(regexp.MustCompile(`^#[^\s,\x07]+$`), "must start with # and have no spaces or commas"),
				},
			},
			"founder": schema.StringAttribute{
				Description:   "The account that registers and owns the channel. It must exist already (for example as an `ergo_account`) and be able to log in with `founder_password`. Changing it replaces the resource.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					stringvalidator.RegexMatches(regexp.MustCompile(`^\S+$`), "must be an account name without spaces"),
				},
			},
			"founder_password": schema.StringAttribute{
				Description: "The password of the founder account. Sensitive. It is used only to log in over IRC (SASL PLAIN, over TLS) and is kept in the Terraform state as configured. After an import the state does not have it: put it in the configuration and apply.",
				Required:    true,
				Sensitive:   true,
				Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"modes": schema.StringAttribute{
				Description: "The channel modes the registered channel keeps, as a `+` and mode letters in ascending order, for example `+nt`. " +
					"The set is exact: a managed mode the server has and the value lacks is removed (a new channel starts with the server's `channels.default-modes`, `+ntC` by default). " +
					"The letters are the ones without an argument: `" + managedChannelModes + "`. Not set: the modes are not managed.",
				Optional:   true,
				Validators: []validator.String{channelModesValidator{}},
			},
			"account_modes": schema.MapAttribute{
				Description: "Persistent channel modes by account (`CS AMODE`): the account name is the key, one of `a` (admin), `o` (operator), `h` (halfop) or `v` (voice) the value, for example `{ bot-hermes = \"o\", cores3 = \"v\" }`. " +
					"The set is exact: an account that has a mode on the server and is not in the map loses it. The founder keeps the founder mode `q` the server gives it unless it is in the map. Not set: the modes are not managed.",
				ElementType: types.StringType,
				Optional:    true,
				Validators: []validator.Map{
					mapvalidator.KeysAre(stringvalidator.RegexMatches(regexp.MustCompile(`^\S+$`), "must be an account name without spaces")),
					mapvalidator.ValueStringsAre(stringvalidator.OneOf("a", "o", "h", "v")),
				},
			},
			"registered_at": schema.StringAttribute{
				Description:   "When the channel was registered (RFC 3339 timestamp, from the server).",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *channelResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*apiClient)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("Expected *apiClient, got %T.", req.ProviderData))
		return
	}
	r.client = c
}

// needIRC reports whether the provider knows where the IRC listener is, and
// adds the error that says what to set when it does not.
func (r *channelResource) needIRC(diags *diag.Diagnostics) bool {
	if r.client != nil && r.client.irc != nil {
		return true
	}
	diags.AddError("The Ergo IRC address is not set",
		"The ergo_channel resource registers the channel over IRC, as the founder. Set irc_address (host:port of a TLS listener of the Ergo server) in the provider block, or the "+envIRCAddress+" environment variable.")
	return false
}

// session logs in as the founder, joins the channel, runs fn and quits. The
// password is used for the login only.
func (r *channelResource) session(ctx context.Context, founder, password, channel string, fn func(*ircSession) error) error {
	s, err := dialIRC(ctx, r.client.irc, founder, password)
	if err != nil {
		return err
	}
	defer s.close()
	if err := s.join(ctx, channel); err != nil {
		return err
	}
	return fn(s)
}

// converge makes the channel match want, changing only what differs from what
// the server has now.
func converge(ctx context.Context, s *ircSession, channel, founder string, want channelWant) error {
	if want.modes != nil {
		flags, err := s.channelModes(ctx, channel)
		if err != nil {
			return err
		}
		wanted := channelFlagSet(strings.TrimPrefix(*want.modes, "+"))
		if add, remove := diffModes(channelFlagSet(flags), wanted); add != "" || remove != "" {
			flags, err = s.changeChannelModes(ctx, channel, add, remove)
			if err != nil {
				return err
			}
			if add, remove := diffModes(channelFlagSet(flags), wanted); add != "" || remove != "" {
				return fmt.Errorf("the server did not apply the channel modes: it has %s, the configuration asks for %s",
					canonicalModes(channelFlagSet(flags)), *want.modes)
			}
		}
	}
	if want.accountModes != nil {
		have, err := s.accountModes(ctx, channel)
		if err != nil {
			return err
		}
		for _, c := range diffAccountModes(founder, have, want.accountModes) {
			if err := s.changeAccountMode(ctx, channel, c.change, c.account); err != nil {
				return fmt.Errorf("CS AMODE %s %s %s: %w", channel, c.change, c.account, err)
			}
		}
	}
	return nil
}

func alreadyRegisteredText(name, owner string) string {
	who := ""
	if owner != "" {
		who = fmt.Sprintf(" (its owner is %q)", owner)
	}
	return fmt.Sprintf("The channel %q is already registered on the server%s. Terraform does not take over a registered channel on its own. "+
		"If it is the channel you mean, import it with `terraform import ergo_channel.<resource name> %s` (founder and founder_password must be in the configuration) and apply again.", name, who, name)
}

func (r *channelResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan channelModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.needIRC(&resp.Diagnostics) {
		return
	}
	want, diags := wantOf(ctx, plan.Modes, plan.AccountModes)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	name, founder := plan.Name.ValueString(), plan.Founder.ValueString()

	// The channel list tells an existing registration before anything is sent.
	info, _, err := r.client.channel(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Reading the Ergo channel list failed", err.Error())
		return
	}
	if info.Registered {
		resp.Diagnostics.AddError("Ergo channel already registered", alreadyRegisteredText(name, info.Owner))
		return
	}

	registered := false
	err = r.session(ctx, founder, plan.FounderPassword.ValueString(), name, func(s *ircSession) error {
		if err := s.registerChannel(ctx, name); err != nil {
			return err
		}
		registered = true
		return converge(ctx, s, name, founder, want)
	})
	// From here on the channel may exist on the server. A failure after the
	// registration leaves it out of the state; the message says how to go on.
	continueHint := ""
	if registered {
		continueHint = fmt.Sprintf(" The channel %q is registered but is not in the Terraform state: import it with `terraform import ergo_channel.<resource name> %s` and apply again.", name, name)
	}
	if err != nil {
		if errors.Is(err, errChannelAlreadyRegistered) {
			resp.Diagnostics.AddError("Ergo channel already registered", alreadyRegisteredText(name, ""))
			return
		}
		resp.Diagnostics.AddError("Registering the Ergo channel failed", err.Error()+continueHint)
		return
	}

	info, _, err = r.client.channel(ctx, name)
	if err == nil && !info.Registered {
		err = errors.New("the channel list does not show the channel as registered")
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading the new Ergo channel failed", err.Error()+continueHint)
		return
	}

	plan.ID = types.StringValue(name)
	plan.RegisteredAt = nullIfEmpty(info.RegisteredAt)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *channelResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state channelModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()

	info, found, err := r.client.channel(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Reading the Ergo channel failed", err.Error())
		return
	}
	// Not registered any more, or registered to someone else: this is not the
	// channel the state is about. Plan to create it again.
	if !found || !info.Registered || (!state.Founder.IsNull() && !strings.EqualFold(state.Founder.ValueString(), info.Owner)) {
		resp.State.RemoveResource(ctx)
		return
	}
	if state.Founder.IsNull() { // after an import
		state.Founder = types.StringValue(info.Owner)
	}
	state.ID = types.StringValue(name)
	state.RegisteredAt = nullIfEmpty(info.RegisteredAt)

	// Modes and account modes are only read over IRC when the state manages
	// them and has the password to log in (an import has neither).
	password := state.FounderPassword.ValueString()
	if password != "" && (!state.Modes.IsNull() || !state.AccountModes.IsNull()) {
		if !r.needIRC(&resp.Diagnostics) {
			return
		}
		founder := state.Founder.ValueString()
		err = r.session(ctx, founder, password, name, func(s *ircSession) error {
			if !state.Modes.IsNull() {
				flags, err := s.channelModes(ctx, name)
				if err != nil {
					return err
				}
				have := channelFlagSet(flags)
				if add, remove := diffModes(have, channelFlagSet(strings.TrimPrefix(state.Modes.ValueString(), "+"))); add != "" || remove != "" {
					state.Modes = types.StringValue(canonicalModes(have))
				}
			}
			if !state.AccountModes.IsNull() {
				have, err := s.accountModes(ctx, name)
				if err != nil {
					return err
				}
				prior := map[string]string{}
				resp.Diagnostics.Append(state.AccountModes.ElementsAs(ctx, &prior, false)...)
				m, diags := types.MapValueFrom(ctx, types.StringType, stateAccountModes(have, founder, prior))
				resp.Diagnostics.Append(diags...)
				state.AccountModes = m
			}
			return nil
		})
		if err != nil {
			resp.Diagnostics.AddError("Reading the Ergo channel over IRC failed", err.Error())
			return
		}
		if resp.Diagnostics.HasError() {
			return
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *channelResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state channelModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()

	// Only the modes and account modes need IRC. A new founder_password alone
	// (for example after an import) is a change of the state only. What is sent
	// is the difference to what the server has now, not to the state: after an
	// import the state does not know the server's modes.
	changed := (!plan.Modes.IsNull() && !plan.Modes.Equal(state.Modes)) ||
		(!plan.AccountModes.IsNull() && !plan.AccountModes.Equal(state.AccountModes))
	if changed {
		if !r.needIRC(&resp.Diagnostics) {
			return
		}
		want, diags := wantOf(ctx, plan.Modes, plan.AccountModes)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		founder := plan.Founder.ValueString()
		err := r.session(ctx, founder, plan.FounderPassword.ValueString(), name, func(s *ircSession) error {
			return converge(ctx, s, name, founder, want)
		})
		if err != nil {
			resp.Diagnostics.AddError("Changing the Ergo channel failed", err.Error())
			return
		}
	}

	plan.ID = state.ID
	plan.RegisteredAt = state.RegisteredAt
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete unregisters the channel (CS UNREGISTER, which asks for a
// confirmation code first). A channel that is not registered any more is done.
func (r *channelResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state channelModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.needIRC(&resp.Diagnostics) {
		return
	}
	name := state.Name.ValueString()
	if state.Founder.IsNull() || state.FounderPassword.ValueString() == "" {
		resp.Diagnostics.AddError("Cannot unregister the Ergo channel",
			fmt.Sprintf("The state has no founder or founder_password for %q (it was imported and never applied). Apply the configuration once, then destroy.", name))
		return
	}
	err := r.session(ctx, state.Founder.ValueString(), state.FounderPassword.ValueString(), name, func(s *ircSession) error {
		return s.unregisterChannel(ctx, name)
	})
	if err != nil && !errors.Is(err, errChannelNotRegistered) {
		resp.Diagnostics.AddError("Unregistering the Ergo channel failed", err.Error())
	}
}

func (r *channelResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	name := strings.TrimSpace(req.ID)
	if !strings.HasPrefix(name, "#") {
		resp.Diagnostics.AddError("Invalid import id", "The import id is the channel name, for example `terraform import ergo_channel.x '#iot'`.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), name)...)
}
