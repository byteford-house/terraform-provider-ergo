package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Test fixtures. They are made up for these tests and belong to no real server.
const (
	testToken     = "unit-test-token-4f8a1c92d7e3b650"
	testPassword  = "unit-test-passphrase-one"
	testPassword2 = "unit-test-passphrase-two"
)

const testRegisteredAt = "2026-12-29T10:00:00.000Z"

type fakeAccount struct {
	name         string
	password     string
	email        string
	alwaysOn     string
	autoAway     string
	replayJoins  string
	registeredAt string
}

// fakeErgo serves the five routes the provider uses, with the answers of Ergo
// v2.19.3 (irc/api.go): among others, account_details answers success false
// with no error code for an account that is not there.
//
// accounts is keyed by lower-case name; requests lists "POST /v1/..." in order.
// hostile makes every error text echo the bearer token and the passphrase of
// the request, the worst a server could do. failRoute, when set, answers that
// route with HTTP 500 and a body that echoes the token.
type fakeErgo struct {
	mu        sync.Mutex
	accounts  map[string]*fakeAccount
	requests  []string
	hostile   bool
	failRoute string
	channels  func() []map[string]any
	srv       *httptest.Server
}

func newFakeErgo(t *testing.T) *fakeErgo {
	t.Helper()
	f := &fakeErgo{accounts: map[string]*fakeAccount{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeErgo) client() *apiClient {
	return newAPIClient(&http.Client{Timeout: 10 * time.Second}, f.srv.URL, testToken)
}

func (f *fakeErgo) add(name, password string) *fakeAccount {
	a := &fakeAccount{name: name, password: password, alwaysOn: "default", autoAway: "default", replayJoins: "commands-only", registeredAt: testRegisteredAt}
	f.mu.Lock()
	f.accounts[strings.ToLower(name)] = a
	f.mu.Unlock()
	return a
}

func (f *fakeErgo) get(name string) *fakeAccount {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accounts[strings.ToLower(name)]
}

func (f *fakeErgo) count(request string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if r == request {
			n++
		}
	}
	return n
}

func (f *fakeErgo) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

type fakeRequest struct {
	AccountName string  `json:"accountName"`
	Passphrase  string  `json:"passphrase"`
	AlwaysOn    *string `json:"alwaysOn"`
	AutoAway    *string `json:"autoAway"`
	Email       *string `json:"email"`
	ReplayJoins *string `json:"replayJoins"`
}

func (f *fakeErgo) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)

	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == f.failRoute {
		http.Error(w, "internal error, token "+testToken, http.StatusInternalServerError)
		return
	}
	var in fakeRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "failed to deserialize json request: "+err.Error(), http.StatusBadRequest)
		return
	}
	reply := func(v map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(code, msg string) {
		if f.hostile {
			msg += " [echo: passphrase=" + in.Passphrase + " token=" + testToken + "]"
		}
		v := map[string]any{"success": false, "errorCode": code}
		if msg != "" {
			v["error"] = msg
		}
		reply(v)
	}
	acct := f.accounts[strings.ToLower(in.AccountName)]
	settings := func() map[string]any {
		return map[string]any{
			"success": true, "alwaysOn": acct.alwaysOn, "autoAway": acct.autoAway,
			"email": acct.email, "replayJoins": acct.replayJoins,
		}
	}

	switch r.URL.Path {
	case routeSaregister:
		switch {
		case acct != nil:
			fail("ACCOUNT_EXISTS", "account already exists")
		case in.Passphrase == "":
			fail("INVALID_PASSPHRASE", "invalid passphrase")
		default:
			f.accounts[strings.ToLower(in.AccountName)] = &fakeAccount{
				name: in.AccountName, password: in.Passphrase, alwaysOn: "default", autoAway: "default",
				replayJoins: "commands-only", registeredAt: testRegisteredAt,
			}
			reply(map[string]any{"success": true})
		}
	case routePasswd:
		switch {
		case acct == nil:
			fail("ACCOUNT_DOES_NOT_EXIST", "")
		case in.Passphrase == "":
			fail("INVALID_PASSPHRASE", "invalid passphrase")
		default:
			acct.password = in.Passphrase
			reply(map[string]any{"success": true})
		}
	case routeSaget:
		if acct == nil {
			fail("ACCOUNT_DOES_NOT_EXIST", "")
			return
		}
		reply(settings())
	case routeSaset:
		if acct == nil {
			fail("ACCOUNT_DOES_NOT_EXIST", "")
			return
		}
		if !validValue(in.AlwaysOn, "default", "on", "off") || !validValue(in.AutoAway, "default", "on", "off") ||
			!validValue(in.ReplayJoins, "commands-only", "on") {
			fail("INVALID_REQUEST", "")
			return
		}
		if in.AlwaysOn != nil {
			acct.alwaysOn = *in.AlwaysOn
		}
		if in.AutoAway != nil {
			acct.autoAway = *in.AutoAway
		}
		if in.Email != nil {
			acct.email = *in.Email
		}
		if in.ReplayJoins != nil {
			acct.replayJoins = *in.ReplayJoins
		}
		reply(settings())
	case routeAccountDetails:
		if acct == nil {
			// Ergo answers success false and no error code.
			reply(map[string]any{"success": false})
			return
		}
		reply(map[string]any{"success": true, "accountName": acct.name, "email": acct.email, "registeredAt": acct.registeredAt})
	case routeList:
		// The channel list of the IRC fake, when a test has one.
		channels := []map[string]any{}
		if f.channels != nil {
			channels = f.channels()
		}
		reply(map[string]any{"success": true, "channels": channels})
	default:
		http.NotFound(w, r)
	}
}

func validValue(v *string, allowed ...string) bool {
	if v == nil {
		return true
	}
	for _, a := range allowed {
		if *v == a {
			return true
		}
	}
	return false
}

// harness calls the resource's CRUD methods with plain values.
type harness struct {
	t      *testing.T
	ctx    context.Context
	r      resource.Resource
	schema schema.Schema
	typ    tftypes.Object
}

func newHarness(t *testing.T, ctx context.Context, c *apiClient) *harness {
	t.Helper()
	return newHarnessFor(t, ctx, NewAccountResource(), c)
}

// newHarnessFor is newHarness for any resource of the provider.
func newHarnessFor(t *testing.T, ctx context.Context, r resource.Resource, c *apiClient) *harness {
	t.Helper()
	var sresp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sresp)
	var cresp resource.ConfigureResponse
	r.(resource.ResourceWithConfigure).Configure(ctx, resource.ConfigureRequest{ProviderData: c}, &cresp)
	if cresp.Diagnostics.HasError() {
		t.Fatal(cresp.Diagnostics)
	}
	return &harness{t: t, ctx: ctx, r: r, schema: sresp.Schema, typ: sresp.Schema.Type().TerraformType(ctx).(tftypes.Object)}
}

var unknown = tftypes.UnknownValue

// object builds an object value; a Go nil is a null and the unknown marker an
// unknown value.
func (h *harness) object(attrs map[string]any) tftypes.Value {
	h.t.Helper()
	vals := map[string]tftypes.Value{}
	for name, typ := range h.typ.AttributeTypes {
		v, ok := attrs[name]
		if !ok {
			v = nil
		}
		vals[name] = tftypes.NewValue(typ, v)
	}
	for name := range attrs {
		if _, ok := h.typ.AttributeTypes[name]; !ok {
			h.t.Fatalf("the schema has no attribute %q", name)
		}
	}
	return tftypes.NewValue(h.typ, vals)
}

// plan is what Terraform plans for a new account: the defaults filled in, the
// computed attributes unknown. Entries of over replace the defaults.
func (h *harness) plan(name, password string, over map[string]any) tftypes.Value {
	attrs := map[string]any{
		"id": unknown, "name": name, "password": password,
		"always_on": "default", "auto_away": "default", "replay_joins": "commands-only", "email": "",
		"registered_at": unknown,
	}
	for k, v := range over {
		attrs[k] = v
	}
	return h.object(attrs)
}

// planFrom is the plan for a change of the account in state: the computed
// attributes keep their state value (UseStateForUnknown).
func (h *harness) planFrom(state tftypes.Value, over map[string]any) tftypes.Value {
	attrs := map[string]any{}
	for _, name := range []string{"id", "name", "password", "always_on", "auto_away", "replay_joins", "email", "registered_at"} {
		attrs[name] = h.attr(state, name)
	}
	for k, v := range over {
		attrs[k] = v
	}
	return h.object(attrs)
}

func (h *harness) empty() tftypes.Value { return tftypes.NewValue(h.typ, nil) }

func (h *harness) create(plan tftypes.Value) (tftypes.Value, string) {
	h.t.Helper()
	resp := resource.CreateResponse{State: tfsdk.State{Schema: h.schema, Raw: h.empty()}}
	h.r.Create(h.ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: h.schema, Raw: plan}}, &resp)
	return resp.State.Raw, diagString(resp.Diagnostics.Errors())
}

// read returns a null state when the resource is gone.
func (h *harness) read(state tftypes.Value) (tftypes.Value, string) {
	h.t.Helper()
	resp := resource.ReadResponse{State: tfsdk.State{Schema: h.schema, Raw: state}}
	h.r.Read(h.ctx, resource.ReadRequest{State: tfsdk.State{Schema: h.schema, Raw: state}}, &resp)
	return resp.State.Raw, diagString(resp.Diagnostics.Errors())
}

func (h *harness) update(plan, state tftypes.Value) (tftypes.Value, string) {
	h.t.Helper()
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: h.schema, Raw: state}}
	h.r.Update(h.ctx, resource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: h.schema, Raw: plan},
		State: tfsdk.State{Schema: h.schema, Raw: state},
	}, &resp)
	return resp.State.Raw, diagString(resp.Diagnostics.Errors())
}

// delete returns the warnings and the errors as text.
func (h *harness) delete(state tftypes.Value) (warnings, errs string) {
	h.t.Helper()
	resp := resource.DeleteResponse{State: tfsdk.State{Schema: h.schema, Raw: state}}
	h.r.Delete(h.ctx, resource.DeleteRequest{State: tfsdk.State{Schema: h.schema, Raw: state}}, &resp)
	return diagString(resp.Diagnostics.Warnings()), diagString(resp.Diagnostics.Errors())
}

func (h *harness) importState(id string) (tftypes.Value, string) {
	h.t.Helper()
	resp := resource.ImportStateResponse{State: tfsdk.State{Schema: h.schema, Raw: h.empty()}}
	h.r.(resource.ResourceWithImportState).ImportState(h.ctx, resource.ImportStateRequest{ID: id}, &resp)
	return resp.State.Raw, diagString(resp.Diagnostics.Errors())
}

func diagString[T interface {
	Summary() string
	Detail() string
}](ds []T) string {
	var parts []string
	for _, d := range ds {
		parts = append(parts, d.Summary()+": "+d.Detail())
	}
	return strings.Join(parts, "; ")
}

// attr returns a string attribute of an object value: the string, nil when
// null, "<unknown>" when unknown.
func (h *harness) attr(obj tftypes.Value, name string) any {
	h.t.Helper()
	var m map[string]tftypes.Value
	if err := obj.As(&m); err != nil {
		h.t.Fatalf("attr %s: %v", name, err)
	}
	v, ok := m[name]
	if !ok {
		h.t.Fatalf("no attribute %q", name)
	}
	if !v.IsKnown() {
		return unknown
	}
	if v.IsNull() {
		return nil
	}
	var s string
	if err := v.As(&s); err != nil {
		h.t.Fatalf("attr %s: %v", name, err)
	}
	return s
}

func (h *harness) mustCreate(plan tftypes.Value) tftypes.Value {
	h.t.Helper()
	st, errs := h.create(plan)
	if errs != "" {
		h.t.Fatalf("create: %s", errs)
	}
	return st
}

func (h *harness) mustRead(state tftypes.Value) tftypes.Value {
	h.t.Helper()
	st, errs := h.read(state)
	if errs != "" {
		h.t.Fatalf("read: %s", errs)
	}
	return st
}

func (h *harness) mustUpdate(plan, state tftypes.Value) tftypes.Value {
	h.t.Helper()
	st, errs := h.update(plan, state)
	if errs != "" {
		h.t.Fatalf("update: %s", errs)
	}
	return st
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}
