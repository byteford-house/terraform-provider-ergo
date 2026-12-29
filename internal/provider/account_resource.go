package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &accountResource{}
	_ resource.ResourceWithConfigure   = &accountResource{}
	_ resource.ResourceWithImportState = &accountResource{}
)

// The default of each setting, as /v1/ns/saget reports it and /v1/ns/saset
// accepts it. replayJoins has a different vocabulary than the other two:
// "commands-only" or "on" (irc/api.go at v2.19.3).
const (
	persistentDefault  = "default"
	replayJoinsDefault = "commands-only"
)

// NewAccountResource returns the ergo_account resource.
func NewAccountResource() resource.Resource { return &accountResource{} }

type accountResource struct {
	client *apiClient
}

type accountModel struct {
	ID           types.String `tfsdk:"id"`
	Name         types.String `tfsdk:"name"`
	Password     types.String `tfsdk:"password"`
	AlwaysOn     types.String `tfsdk:"always_on"`
	AutoAway     types.String `tfsdk:"auto_away"`
	ReplayJoins  types.String `tfsdk:"replay_joins"`
	Email        types.String `tfsdk:"email"`
	RegisteredAt types.String `tfsdk:"registered_at"`
}

func (m accountModel) settings() accountSettings {
	return accountSettings{
		AlwaysOn:    m.AlwaysOn.ValueString(),
		AutoAway:    m.AutoAway.ValueString(),
		Email:       m.Email.ValueString(),
		ReplayJoins: m.ReplayJoins.ValueString(),
	}
}

func (s accountSettings) isDefault() bool {
	return s.AlwaysOn == persistentDefault && s.AutoAway == persistentDefault &&
		s.ReplayJoins == replayJoinsDefault && s.Email == ""
}

// nullIfEmpty turns "" into a null string, so that a value the server does
// not have is null both after create and after read.
func nullIfEmpty(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

func (r *accountResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_account"
}

func (r *accountResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	persistent := func(what string) schema.StringAttribute {
		return schema.StringAttribute{
			Description: what + " One of `default`, `on` or `off`; `default` leaves the choice to the server config. Defaults to `default`.",
			Optional:    true,
			Computed:    true,
			Default:     stringdefault.StaticString(persistentDefault),
			Validators:  []validator.String{stringvalidator.OneOf("default", "on", "off")},
		}
	}
	resp.Schema = schema.Schema{
		Description: "An account of an Ergo IRC server (the NickServ account of `NS REGISTER`), managed through the Ergo HTTP API (`/v1/saregister`, `/v1/ns/passwd`, `/v1/ns/saset`). " +
			"Needs Ergo v2.19.3 or later. The password cannot be read back from the server: it is kept in the Terraform state (sensitive) and a change made outside Terraform is not detected. " +
			"Destroying the resource does NOT delete the account on the server: Ergo v2.19.3 has no HTTP route to do that; it only removes the account from the state.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The account name. Use it to import: `terraform import ergo_account.x <name>`.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Description:   "The account name. Changing it replaces the resource (a new account is registered; the old one stays on the server).",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"password": schema.StringAttribute{
				Description: "The account password (passphrase). Sensitive. The server never returns it, so it is kept in the Terraform state as planned; a password changed outside Terraform is not detected. Changing it runs `/v1/ns/passwd`. After an import the state has no password and the next apply sets the configured one.",
				Required:    true,
				Sensitive:   true,
				Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"always_on": persistent("Whether the account stays online while no client is connected (the `ALWAYS-ON` setting of `NS SET`)."),
			"auto_away": persistent("Whether the account is marked away when its last client disconnects (the `AUTOAWAY` setting)."),
			"replay_joins": schema.StringAttribute{
				Description: "Whether join and part lines are replayed to the account's clients on reconnect (the `REPLAY-JOINS` setting). One of `commands-only` or `on` (the vocabulary of `/v1/ns/saget`; there is no `default` or `off`). Defaults to `commands-only`, which is also what the server uses when nothing was set.",
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString(replayJoinsDefault),
				Validators:  []validator.String{stringvalidator.OneOf(replayJoinsDefault, "on")},
			},
			"email": schema.StringAttribute{
				Description: "Email address of the account. Defaults to an empty string (none).",
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString(""),
			},
			"registered_at": schema.StringAttribute{
				Description:   "When the account was registered (RFC 3339 timestamp, from the server).",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *accountResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *accountResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan accountModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()

	if err := r.client.register(ctx, name, plan.Password.ValueString()); err != nil {
		if hasCode(err, codeAccountExists) {
			resp.Diagnostics.AddError("Ergo account already exists",
				fmt.Sprintf("The account %q is already registered on the server (or its name is reserved by the server config). "+
					"Terraform does not take over an existing account on its own. If it is the account you mean, import it with "+
					"`terraform import ergo_account.<resource name> %s` and apply again (the configured password is then set).", name, name))
			return
		}
		resp.Diagnostics.AddError("Registering the Ergo account failed", err.Error())
		return
	}

	// From here on the account exists on the server. A failure below leaves it
	// out of the state; the message says how to continue.
	continueHint := fmt.Sprintf(" The account %q is registered but is not in the Terraform state: import it with `terraform import ergo_account.<resource name> %s` and apply again.", name, name)

	if s := plan.settings(); !s.isDefault() {
		if err := r.client.setSettings(ctx, name, s); err != nil {
			resp.Diagnostics.AddError("Setting the Ergo account settings failed", err.Error()+continueHint)
			return
		}
	}
	d, err := r.client.details(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Reading the new Ergo account failed", err.Error()+continueHint)
		return
	}

	plan.ID = types.StringValue(name)
	plan.RegisteredAt = nullIfEmpty(d.RegisteredAt)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *accountResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state accountModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()

	var s accountSettings
	d, err := r.client.details(ctx, name)
	if err == nil {
		s, err = r.client.getSettings(ctx, name)
	}
	if errors.Is(err, errAccountNotFound) {
		// Gone on the server: plan to create it again.
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading the Ergo account failed", err.Error())
		return
	}

	// state.Name stays as configured (or imported): the server casefolds account
	// names, and changing its case here would plan a replacement.
	state.ID = types.StringValue(name)
	state.AlwaysOn = types.StringValue(s.AlwaysOn)
	state.AutoAway = types.StringValue(s.AutoAway)
	state.ReplayJoins = types.StringValue(s.ReplayJoins)
	state.Email = types.StringValue(s.Email)
	state.RegisteredAt = nullIfEmpty(d.RegisteredAt)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *accountResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state accountModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()

	// An imported account has no password in the state: the configured one is set.
	if !plan.Password.Equal(state.Password) {
		if err := r.client.setPassword(ctx, name, plan.Password.ValueString()); err != nil {
			resp.Diagnostics.AddError("Changing the password of the Ergo account failed", err.Error())
			return
		}
		// Record it now, so that a failure below does not lose the change.
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("password"), plan.Password)...)
	}
	if plan.settings() != state.settings() {
		if err := r.client.setSettings(ctx, name, plan.settings()); err != nil {
			resp.Diagnostics.AddError("Changing the settings of the Ergo account failed", err.Error())
			return
		}
	}

	plan.ID = state.ID
	plan.RegisteredAt = state.RegisteredAt
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete only forgets the account: Ergo v2.19.3 has no HTTP route that
// unregisters one.
func (r *accountResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state accountModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := state.Name.ValueString()
	resp.Diagnostics.AddWarning("The Ergo account was not deleted on the server",
		fmt.Sprintf("The account %q is removed from the Terraform state only: the HTTP API of Ergo v2.19.3 has no route that unregisters an account, "+
			"so it still exists on the server with its last password and settings. To delete it, use NS UNREGISTER over IRC "+
			"(as the account itself or as an operator), or, on a newer Ergo that has it, POST /v1/ns/suspend/add. "+
			"Registering %q again with Terraform fails with ACCOUNT_EXISTS until that is done; import the account instead.", name, name))
}

func (r *accountResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	name := strings.TrimSpace(req.ID)
	if name == "" {
		resp.Diagnostics.AddError("Invalid import id", "The import id is the account name, for example `terraform import ergo_account.x alice`.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), name)...)
}
