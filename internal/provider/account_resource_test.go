package provider

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"
)

func TestAccountResourceHasAValidSchema(t *testing.T) {
	ctx := context.Background()
	r := NewAccountResource()
	var meta resource.MetadataResponse
	r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "ergo"}, &meta)
	eq(t, "type name", meta.TypeName, "ergo_account")

	var s resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &s)
	if diags := s.Schema.ValidateImplementation(ctx); diags.HasError() {
		t.Fatalf("invalid schema: %v", diags)
	}
	// The password is the only secret the resource holds.
	for name, a := range s.Schema.Attributes {
		if want := name == "password"; a.IsSensitive() != want {
			t.Errorf("%s: sensitive = %v, want %v", name, a.IsSensitive(), want)
		}
	}
	if _, ok := r.(resource.ResourceWithImportState); !ok {
		t.Error("the resource must support import")
	}
	registered := (&ergoProvider{}).Resources(ctx)
	if len(registered) != 2 {
		t.Fatalf("the provider must register ergo_account and ergo_channel, got %d resources", len(registered))
	}
	if _, ok := registered[0]().(*accountResource); !ok {
		t.Errorf("the first registered resource is %T, want *accountResource", registered[0]())
	}
	if _, ok := registered[1]().(*channelResource); !ok {
		t.Errorf("the second registered resource is %T, want *channelResource", registered[1]())
	}
}

// Create, then Read, gives the same state: a second apply has nothing to do.
func TestCreateThenReadIsStable(t *testing.T) {
	f := newFakeErgo(t)
	h := newHarness(t, context.Background(), f.client())

	state := h.mustCreate(h.plan("alice", testPassword, map[string]any{
		"always_on": "on", "auto_away": "off", "replay_joins": "on", "email": "alice@example.com",
	}))
	eq(t, "id", h.attr(state, "id"), "alice")
	eq(t, "registered_at", h.attr(state, "registered_at"), testRegisteredAt)
	eq(t, "password kept from the plan", h.attr(state, "password"), testPassword)

	a := f.get("alice")
	if a == nil {
		t.Fatal("the account was not registered on the server")
	}
	eq(t, "server password", a.password, testPassword)
	eq(t, "server always_on", a.alwaysOn, "on")
	eq(t, "server auto_away", a.autoAway, "off")
	eq(t, "server replay_joins", a.replayJoins, "on")
	eq(t, "server email", a.email, "alice@example.com")

	read := h.mustRead(state)
	if !read.Equal(state) {
		t.Errorf("read changed the state after create:\n create: %v\n read:   %v", state, read)
	}
	// Reading again changes nothing, and reads only.
	f.reset()
	if again := h.mustRead(read); !again.Equal(read) {
		t.Errorf("a second read changed the state:\n%v\n%v", read, again)
	}
	eq(t, "writes during read", f.count("POST "+routeSaregister)+f.count("POST "+routeSaset)+f.count("POST "+routePasswd), 0)
}

// An account with only default settings needs no saset call, and is stable too.
func TestCreateWithDefaultsMakesNoSasetCall(t *testing.T) {
	f := newFakeErgo(t)
	h := newHarness(t, context.Background(), f.client())

	state := h.mustCreate(h.plan("bob", testPassword, nil))
	eq(t, "saregister calls", f.count("POST "+routeSaregister), 1)
	eq(t, "saset calls", f.count("POST "+routeSaset), 0)
	eq(t, "email", h.attr(state, "email"), "")
	if read := h.mustRead(state); !read.Equal(state) {
		t.Errorf("read changed the state after create:\n create: %v\n read:   %v", state, read)
	}
}

func TestAccountExistsPointsToImport(t *testing.T) {
	f := newFakeErgo(t)
	f.add("alice", "some other passphrase")
	h := newHarness(t, context.Background(), f.client())

	_, errs := h.create(h.plan("alice", testPassword, nil))
	for _, want := range []string{"already exists", "terraform import ergo_account.", "alice"} {
		if !strings.Contains(errs, want) {
			t.Errorf("the error does not contain %q: %s", want, errs)
		}
	}
	eq(t, "the existing password is untouched", f.get("alice").password, "some other passphrase")
	eq(t, "saset calls after a failed register", f.count("POST "+routeSaset), 0)
}

func TestReadRemovesAGoneAccountFromTheState(t *testing.T) {
	f := newFakeErgo(t)
	h := newHarness(t, context.Background(), f.client())
	state := h.mustCreate(h.plan("alice", testPassword, nil))

	// account_details answers success false with no error code, as Ergo does.
	delete(f.accounts, "alice")
	gone, errs := h.read(state)
	if errs != "" {
		t.Fatalf("read of a gone account must not fail: %s", errs)
	}
	if !gone.IsNull() {
		t.Errorf("the state must be removed, got %v", gone)
	}
}

func TestReadSeesSettingsChangedOnTheServer(t *testing.T) {
	f := newFakeErgo(t)
	h := newHarness(t, context.Background(), f.client())
	state := h.mustCreate(h.plan("alice", testPassword, nil))

	f.get("alice").alwaysOn = "on"
	f.get("alice").email = "changed@example.com"
	f.get("alice").password = "changed on the server"
	read := h.mustRead(state)
	eq(t, "always_on", h.attr(read, "always_on"), "on")
	eq(t, "email", h.attr(read, "email"), "changed@example.com")
	// The password cannot be read back: the state keeps the planned one.
	eq(t, "password", h.attr(read, "password"), testPassword)
}

func TestUpdateChangesPasswordAndSettings(t *testing.T) {
	f := newFakeErgo(t)
	h := newHarness(t, context.Background(), f.client())
	state := h.mustCreate(h.plan("alice", testPassword, nil))
	f.reset()

	// Only the password changes: passwd, no saset.
	state = h.mustUpdate(h.planFrom(state, map[string]any{"password": testPassword2}), state)
	eq(t, "passwd calls", f.count("POST "+routePasswd), 1)
	eq(t, "saset calls", f.count("POST "+routeSaset), 0)
	eq(t, "server password", f.get("alice").password, testPassword2)
	eq(t, "state password", h.attr(state, "password"), testPassword2)
	eq(t, "registered_at kept", h.attr(state, "registered_at"), testRegisteredAt)

	// Only a setting changes: saset, no passwd.
	f.reset()
	state = h.mustUpdate(h.planFrom(state, map[string]any{"auto_away": "on", "email": "a@example.com"}), state)
	eq(t, "passwd calls", f.count("POST "+routePasswd), 0)
	eq(t, "saset calls", f.count("POST "+routeSaset), 1)
	eq(t, "server auto_away", f.get("alice").autoAway, "on")
	eq(t, "server email", f.get("alice").email, "a@example.com")
	if read := h.mustRead(state); !read.Equal(state) {
		t.Errorf("read changed the state after update:\n update: %v\n read:   %v", state, read)
	}
}

func TestUpdateOfAGoneAccountFails(t *testing.T) {
	f := newFakeErgo(t)
	h := newHarness(t, context.Background(), f.client())
	state := h.mustCreate(h.plan("alice", testPassword, nil))
	delete(f.accounts, "alice")

	_, errs := h.update(h.planFrom(state, map[string]any{"password": testPassword2}), state)
	if errs == "" {
		t.Error("changing the password of a gone account must fail")
	}
}

// Delete forgets the account and says so; the account stays on the server.
func TestDeleteOnlyWarns(t *testing.T) {
	f := newFakeErgo(t)
	h := newHarness(t, context.Background(), f.client())
	state := h.mustCreate(h.plan("alice", testPassword, nil))
	f.reset()

	warnings, errs := h.delete(state)
	if errs != "" {
		t.Fatalf("delete failed: %s", errs)
	}
	for _, want := range []string{"alice", "NS UNREGISTER", "/v1/ns/suspend/add", "not deleted"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("the warning does not contain %q: %s", want, warnings)
		}
	}
	if f.get("alice") == nil {
		t.Error("the account must stay on the server")
	}
	if n := len(f.requests); n != 0 {
		t.Errorf("delete made %d requests: %v", n, f.requests)
	}
}

func TestImportSetsIDAndName(t *testing.T) {
	f := newFakeErgo(t)
	f.add("alice", "x")
	h := newHarness(t, context.Background(), f.client())

	imported, errs := h.importState("alice")
	if errs != "" {
		t.Fatalf("import: %s", errs)
	}
	eq(t, "id", h.attr(imported, "id"), "alice")
	eq(t, "name", h.attr(imported, "name"), "alice")
	eq(t, "password", h.attr(imported, "password"), nil)

	// Read fills in the rest; the password stays null, so the next plan sets it.
	read := h.mustRead(imported)
	eq(t, "registered_at", h.attr(read, "registered_at"), testRegisteredAt)
	eq(t, "always_on", h.attr(read, "always_on"), "default")
	eq(t, "password after read", h.attr(read, "password"), nil)
	state := h.mustUpdate(h.planFrom(read, map[string]any{"password": testPassword}), read)
	eq(t, "server password after the first apply", f.get("alice").password, testPassword)
	eq(t, "state password", h.attr(state, "password"), testPassword)

	if _, errs := h.importState("  "); errs == "" {
		t.Error("an empty import id must fail")
	}
}

// Nothing the provider logs or reports holds the bearer token or a passphrase,
// even when the server echoes them in its error texts and bodies.
func TestSecretsReachNeitherLogsNorErrors(t *testing.T) {
	var logs bytes.Buffer
	ctx := tflogtest.RootLogger(context.Background(), &logs)

	f := newFakeErgo(t)
	f.hostile = true
	f.add("taken", "x")
	h := newHarness(t, ctx, f.client())

	var texts []string
	// ACCOUNT_EXISTS with an echoing message.
	_, errs := h.create(h.plan("taken", testPassword, nil))
	texts = append(texts, errs)
	// INVALID_PASSPHRASE with an echoing message.
	_, errs = h.create(h.plan("fresh", "", nil))
	texts = append(texts, errs)
	// A wrong token: HTTP 401.
	wrong := newAPIClient(f.client().hc, f.srv.URL, "not-"+testToken)
	_, errs = newHarness(t, ctx, wrong).create(h.plan("fresh", testPassword, nil))
	texts = append(texts, errs)
	// HTTP 500 with a body that echoes the token, on each route in turn; the
	// call that uses the route must fail.
	state := h.mustCreate(h.plan("alice", testPassword, map[string]any{"always_on": "on"}))
	calls := []struct {
		route string
		do    func() string
	}{
		{routeSaregister, func() string { _, e := h.create(h.plan("other", testPassword, nil)); return e }},
		{routePasswd, func() string {
			_, e := h.update(h.planFrom(state, map[string]any{"password": testPassword2}), state)
			return e
		}},
		{routeSaset, func() string {
			_, e := h.update(h.planFrom(state, map[string]any{"email": "x@example.com"}), state)
			return e
		}},
		{routeSaget, func() string { _, e := h.read(state); return e }},
		{routeAccountDetails, func() string { _, e := h.read(state); return e }},
	}
	for _, c := range calls {
		f.failRoute = c.route
		e := c.do()
		if e == "" {
			t.Errorf("a failing %s must fail the call that uses it", c.route)
		}
		texts = append(texts, e)
	}
	f.failRoute = ""
	// A server that is not there at all.
	f.srv.Close()
	_, errs = h.read(state)
	if errs == "" {
		t.Error("reading from a closed server must fail")
	}
	texts = append(texts, errs)

	for _, text := range texts {
		if text == "" {
			t.Error("an expected failure gave no error text")
		}
		for _, secret := range []string{testToken, testPassword, testPassword2} {
			if strings.Contains(text, secret) {
				t.Errorf("an error text contains %q: %s", secret, text)
			}
		}
	}

	if !strings.Contains(logs.String(), "Ergo API request") {
		t.Fatalf("the test captured no provider log line, so it proves nothing: %q", logs.String())
	}
	for _, secret := range []string{testToken, testPassword, testPassword2} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log contains %q:\n%s", secret, logs.String())
		}
	}
}

func TestScrub(t *testing.T) {
	got := scrub(`token abc"def and pass`+" "+`abc\"def end`, `abc"def`, "pass", "")
	if strings.Contains(got, "abc") || strings.Contains(got, "pass") {
		t.Errorf("scrub left a secret: %q", got)
	}
	if got := scrub("nothing to hide"); got != "nothing to hide" {
		t.Errorf("scrub changed text without secrets: %q", got)
	}
}
