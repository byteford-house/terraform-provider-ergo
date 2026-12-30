package provider

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"
)

const chanName = "#iot"

const chanFounder = "bot-hermes"

// wrongPassword is not the password of any account of the fakes.
const wrongPassword = "unit-test-wrong-passphrase"

// chanFixture is the channel resource against a fake Ergo HTTP API and a fake
// IRC server that share one channel list.
type chanFixture struct {
	t      *testing.T
	api    *fakeErgo
	irc    *fakeIRC
	client *apiClient
	h      *harness
}

func newChanFixture(t *testing.T, ctx context.Context) *chanFixture {
	t.Helper()
	cf := &chanFixture{t: t, api: newFakeErgo(t), irc: newFakeIRC(t)}
	cf.irc.addAccount(chanFounder, testPassword)
	cf.irc.addAccount("cores3", testPassword2)
	cf.irc.addAccount("ops-l1", testPassword2)
	cf.api.channels = cf.irc.listing
	cf.client = cf.api.client()
	cf.client.irc = cf.irc.config()
	cf.h = newHarnessFor(t, ctx, NewChannelResource(), cf.client)
	return cf
}

// kv builds the overrides of plan and planFrom from alternating names and values.
func kv(pairs ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		m[pairs[i].(string)] = pairs[i+1]
	}
	return m
}

// tfStrings is a map of strings as the attribute account_modes takes it.
func tfStrings(m map[string]string) map[string]tftypes.Value {
	out := map[string]tftypes.Value{}
	for k, v := range m {
		out[k] = tftypes.NewValue(tftypes.String, v)
	}
	return out
}

// plan is what Terraform plans for a new channel: the computed attributes
// unknown, everything else as configured (over replaces the defaults).
func (cf *chanFixture) plan(over map[string]any) tftypes.Value {
	attrs := map[string]any{
		"id": unknown, "name": chanName, "founder": chanFounder, "founder_password": testPassword,
		"modes": nil, "account_modes": nil, "registered_at": unknown,
	}
	for k, v := range over {
		attrs[k] = v
	}
	return cf.h.object(attrs)
}

func (cf *chanFixture) rawAttr(obj tftypes.Value, name string) tftypes.Value {
	cf.t.Helper()
	var m map[string]tftypes.Value
	if err := obj.As(&m); err != nil {
		cf.t.Fatalf("attr %s: %v", name, err)
	}
	return m[name]
}

// mapAttr is the account_modes of an object value: nil when null.
func (cf *chanFixture) mapAttr(obj tftypes.Value) any {
	cf.t.Helper()
	v := cf.rawAttr(obj, "account_modes")
	if v.IsNull() {
		return nil
	}
	var m map[string]tftypes.Value
	if err := v.As(&m); err != nil {
		cf.t.Fatalf("account_modes: %v", err)
	}
	return m
}

// accountModes is the account_modes of a state as a Go map: nil when null.
func (cf *chanFixture) accountModes(obj tftypes.Value) map[string]string {
	cf.t.Helper()
	m, ok := cf.mapAttr(obj).(map[string]tftypes.Value)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		var s string
		if err := v.As(&s); err != nil {
			cf.t.Fatalf("account_modes[%s]: %v", k, err)
		}
		out[k] = s
	}
	return out
}

// planFrom is the plan for a change of the channel in state.
func (cf *chanFixture) planFrom(state tftypes.Value, over map[string]any) tftypes.Value {
	attrs := map[string]any{}
	for _, name := range []string{"id", "name", "founder", "founder_password", "modes", "registered_at"} {
		attrs[name] = cf.h.attr(state, name)
	}
	attrs["account_modes"] = cf.mapAttr(state)
	for k, v := range over {
		attrs[k] = v
	}
	return cf.h.object(attrs)
}

// lineCount says how often a line is expected among the lines a client sent.
type lineCount struct {
	line string
	n    int
}

func (cf *chanFixture) checkCounts(lines []string, want []lineCount) {
	cf.t.Helper()
	for _, w := range want {
		eq(cf.t, "count of "+w.line, countLines(lines, w.line), w.n)
	}
}

func countLines(lines []string, want string) int {
	n := 0
	for _, l := range lines {
		if l == want {
			n++
		}
	}
	return n
}

func countPrefix(lines []string, prefix string) int {
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// onlyLoginAndReads fails for any line a client sent that is not part of a
// login, a JOIN, a read or the QUIT: no registration, no mode change.
func onlyLoginAndReads(t *testing.T, lines []string, channel string) {
	t.Helper()
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "CAP "), strings.HasPrefix(l, "NICK "), strings.HasPrefix(l, "USER "),
			strings.HasPrefix(l, "AUTHENTICATE"), strings.HasPrefix(l, "QUIT"),
			l == "JOIN "+channel, l == "MODE "+channel, l == "CS AMODE "+channel:
		default:
			t.Errorf("a command that is not login, JOIN, read or QUIT: %q (all: %q)", l, lines)
		}
	}
}

func TestChannelResourceHasAValidSchema(t *testing.T) {
	ctx := context.Background()
	r := NewChannelResource()
	var meta resource.MetadataResponse
	r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "ergo"}, &meta)
	eq(t, "type name", meta.TypeName, "ergo_channel")

	var s resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &s)
	if diags := s.Schema.ValidateImplementation(ctx); diags.HasError() {
		t.Fatalf("invalid schema: %v", diags)
	}
	eq(t, "attributes", len(s.Schema.Attributes), 7)
	for _, name := range []string{"name", "founder", "founder_password"} {
		if !s.Schema.Attributes[name].IsRequired() {
			t.Errorf("%s must be required", name)
		}
	}
	for _, name := range []string{"modes", "account_modes"} {
		if !s.Schema.Attributes[name].IsOptional() {
			t.Errorf("%s must be optional", name)
		}
	}
	for _, name := range []string{"id", "registered_at"} {
		if !s.Schema.Attributes[name].IsComputed() {
			t.Errorf("%s must be computed", name)
		}
	}
	// The founder's password is the only secret the resource holds.
	for name, a := range s.Schema.Attributes {
		if want := name == "founder_password"; a.IsSensitive() != want {
			t.Errorf("%s: sensitive = %v, want %v", name, a.IsSensitive(), want)
		}
	}
	if _, ok := r.(resource.ResourceWithImportState); !ok {
		t.Error("the resource must support import")
	}
}

// First apply: one login, one REGISTER, the MODE and the AMODE lines, QUIT.
// Second apply (refresh, then an empty plan): login, JOIN, the two reads, QUIT.
func TestFirstApplyRegistersOnceAndSecondApplyOnlyReads(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	state := cf.h.mustCreate(cf.plan(kv(
		"modes", "+nt",
		"account_modes", tfStrings(map[string]string{"bot-hermes": "o", "cores3": "v"}),
	)))
	eq(t, "id", cf.h.attr(state, "id"), chanName)
	eq(t, "registered_at", cf.h.attr(state, "registered_at"), fakeIRCRegisteredAt)
	eq(t, "modes", cf.h.attr(state, "modes"), "+nt")
	eq(t, "founder_password kept as planned", cf.h.attr(state, "founder_password"), testPassword)

	first := cf.irc.commands()
	cf.checkCounts(first, []lineCount{
		{"JOIN #iot", 1},
		{"CS REGISTER #iot", 1},
		{"MODE #iot -C", 1}, // the server's default +ntC, without the C
		{"CS AMODE #iot +o bot-hermes", 1},
		{"CS AMODE #iot +v cores3", 1},
	})
	eq(t, "QUIT lines", countPrefix(first, "QUIT"), 1)
	eq(t, "logins", cf.irc.connections(), 1)
	if reg, mode := slices.Index(first, "CS REGISTER #iot"), slices.Index(first, "MODE #iot -C"); reg < 0 || reg > mode {
		t.Errorf("REGISTER must come before MODE: %q", first)
	}
	eq(t, "server modes", cf.irc.flagsOf(t, chanName), "+nt")
	if got := cf.irc.amodesOf(t, chanName); len(got) != 2 || got["bot-hermes"] != "o" || got["cores3"] != "v" {
		t.Errorf("server account modes = %v", got)
	}

	// Second apply: Terraform refreshes the resource, finds nothing to change
	// and does not call Update.
	cf.irc.resetCommands()
	read := cf.h.mustRead(state)
	if !read.Equal(state) {
		t.Errorf("the refresh changed the state, the plan would not be empty:\n apply: %v\n read:  %v", state, read)
	}
	second := cf.irc.commands()
	onlyLoginAndReads(t, second, chanName)
	cf.checkCounts(second, []lineCount{{"JOIN #iot", 1}, {"MODE #iot", 1}, {"CS AMODE #iot", 1}})
	eq(t, "REGISTER lines over both applies", countPrefix(first, "CS REGISTER")+countPrefix(second, "CS REGISTER"), 1)
	eq(t, "logins", cf.irc.connections(), 2)
}

func TestCreateWithoutModesLeavesThemAlone(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	state := cf.h.mustCreate(cf.plan(nil))
	eq(t, "modes", cf.h.attr(state, "modes"), nil)
	if cf.accountModes(state) != nil {
		t.Errorf("account_modes must stay null, got %v", cf.accountModes(state))
	}
	lines := cf.irc.commands()
	eq(t, "MODE lines", countPrefix(lines, "MODE "), 0)
	eq(t, "AMODE lines", countPrefix(lines, "CS AMODE "), 0)
	eq(t, "server modes are the default", cf.irc.flagsOf(t, chanName), "+Cnt")

	// Nothing to compare: a refresh asks the HTTP API only and never logs in.
	logins := cf.irc.connections()
	if read := cf.h.mustRead(state); !read.Equal(state) {
		t.Errorf("read changed the state: %v vs %v", state, read)
	}
	eq(t, "logins during read", cf.irc.connections(), logins)
}

func TestAnAlreadyRegisteredChannelPointsToImport(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	cf.irc.preRegister(chanName, "someone-else")

	_, errs := cf.h.create(cf.plan(nil))
	for _, want := range []string{"already registered", "someone-else", "terraform import ergo_channel.", chanName} {
		if !strings.Contains(errs, want) {
			t.Errorf("the error does not contain %q: %s", want, errs)
		}
	}
	// Found in the channel list, so no connection was made and nothing changed.
	eq(t, "logins", cf.irc.connections(), 0)
	cf.irc.with(t, chanName, func(ch *fakeChannel) { eq(t, "owner", ch.founder, "someone-else") })
}

// The server's own refusal, when the list did not show the registration yet.
func TestRegisterNoticeOfAnExistingRegistrationIsAnError(t *testing.T) {
	irc := newFakeIRC(t)
	irc.addAccount(chanFounder, testPassword)
	irc.preRegister(chanName, chanFounder)

	ctx := context.Background()
	s, err := dialIRC(ctx, irc.config(), chanFounder, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if err := s.join(ctx, chanName); err != nil {
		t.Fatal(err)
	}
	if err := s.registerChannel(ctx, chanName); !errors.Is(err, errChannelAlreadyRegistered) {
		t.Errorf("registerChannel = %v, want errChannelAlreadyRegistered", err)
	}
}

func TestReadRemovesAGoneChannelFromTheState(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	state := cf.h.mustCreate(cf.plan(kv("modes", "+nt")))

	// Unregistered on the server (the channel still exists while somebody is in it).
	cf.irc.with(t, chanName, func(ch *fakeChannel) { ch.registered = false })
	gone, errs := cf.h.read(state)
	if errs != "" {
		t.Fatalf("read of an unregistered channel must not fail: %s", errs)
	}
	if !gone.IsNull() {
		t.Errorf("the state must be removed, got %v", gone)
	}

	// Registered again, but to somebody else: not the same channel any more.
	cf.irc.with(t, chanName, func(ch *fakeChannel) { ch.registered, ch.founder = true, "someone-else" })
	if other, _ := cf.h.read(state); !other.IsNull() {
		t.Errorf("a channel owned by another account must leave the state, got %v", other)
	}

	// A channel the server does not know at all.
	cf.irc.mu.Lock()
	delete(cf.irc.channels, chanName)
	cf.irc.mu.Unlock()
	if missing, _ := cf.h.read(state); !missing.IsNull() {
		t.Errorf("an unknown channel must leave the state, got %v", missing)
	}
}

func TestReadSeesModesChangedOnTheServer(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	config := kv(
		"modes", "+nt",
		"account_modes", tfStrings(map[string]string{"bot-hermes": "o", "cores3": "v"}),
	)
	state := cf.h.mustCreate(cf.plan(config))

	cf.irc.with(t, chanName, func(ch *fakeChannel) {
		ch.flags['m'] = true
		ch.amodes["cores3"] = "o"
		ch.amodes["ops-l1"] = "v"
	})
	read := cf.h.mustRead(state)
	eq(t, "modes", cf.h.attr(read, "modes"), "+mnt")
	got := cf.accountModes(read)
	if len(got) != 3 || got["bot-hermes"] != "o" || got["cores3"] != "o" || got["ops-l1"] != "v" {
		t.Errorf("account_modes = %v", got)
	}

	// Applying the configuration again changes the differences back, and only those.
	cf.irc.resetCommands()
	cf.h.mustUpdate(cf.planFrom(read, config), read)
	lines := cf.irc.commands()
	cf.checkCounts(lines, []lineCount{
		{"MODE #iot -m", 1},
		{"CS AMODE #iot +v cores3", 1},
		{"CS AMODE #iot -v ops-l1", 1},
		{"CS AMODE #iot +o bot-hermes", 0},
	})
	eq(t, "REGISTER lines", countPrefix(lines, "CS REGISTER"), 0)
	eq(t, "server modes", cf.irc.flagsOf(t, chanName), "+nt")
}

func TestUpdateSendsOnlyTheDifferences(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	state := cf.h.mustCreate(cf.plan(kv(
		"modes", "+nt",
		"account_modes", tfStrings(map[string]string{"bot-hermes": "o", "cores3": "v"}),
	)))

	cf.irc.resetCommands()
	state = cf.h.mustUpdate(cf.planFrom(state, kv(
		"modes", "+mnt",
		"account_modes", tfStrings(map[string]string{"bot-hermes": "o", "cores3": "o", "ops-l1": "v"}),
	)), state)
	lines := cf.irc.commands()
	cf.checkCounts(lines, []lineCount{
		{"MODE #iot +m", 1},
		{"CS AMODE #iot +o cores3", 1},
		{"CS AMODE #iot +v ops-l1", 1},
		{"CS AMODE #iot +o bot-hermes", 0},
	})
	eq(t, "REGISTER lines", countPrefix(lines, "CS REGISTER"), 0)
	eq(t, "modes in the state", cf.h.attr(state, "modes"), "+mnt")
	eq(t, "registered_at kept", cf.h.attr(state, "registered_at"), fakeIRCRegisteredAt)
	eq(t, "server modes", cf.irc.flagsOf(t, chanName), "+mnt")

	// Dropping an account from the map removes its mode.
	cf.irc.resetCommands()
	state = cf.h.mustUpdate(cf.planFrom(state, kv(
		"account_modes", tfStrings(map[string]string{"bot-hermes": "o"}),
	)), state)
	lines = cf.irc.commands()
	cf.checkCounts(lines, []lineCount{{"CS AMODE #iot -o cores3", 1}, {"CS AMODE #iot -v ops-l1", 1}})
	eq(t, "MODE changes", countPrefix(lines, "MODE #iot +")+countPrefix(lines, "MODE #iot -"), 0)
	if got := cf.irc.amodesOf(t, chanName); len(got) != 1 || got["bot-hermes"] != "o" {
		t.Errorf("server account modes = %v", got)
	}
	if got := cf.accountModes(state); len(got) != 1 {
		t.Errorf("account_modes in the state = %v", got)
	}

	// Taking the founder out of the map gives it back its founder mode, and
	// the server's own +q for the founder is not drift.
	state = cf.h.mustUpdate(cf.planFrom(state, kv("account_modes", tfStrings(map[string]string{}))), state)
	eq(t, "founder mode", cf.irc.amodesOf(t, chanName)["bot-hermes"], "q")
	if read := cf.h.mustRead(state); !read.Equal(state) {
		t.Errorf("an empty account_modes must read back as empty: %v vs %v", state, read)
	}
}

// A new founder_password is a change of the state only: it needs no login.
func TestUpdateOfThePasswordAloneMakesNoConnection(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	state := cf.h.mustCreate(cf.plan(kv("modes", "+nt")))
	logins := cf.irc.connections()

	state = cf.h.mustUpdate(cf.planFrom(state, kv("founder_password", "a-new-unit-test-passphrase")), state)
	eq(t, "logins", cf.irc.connections(), logins)
	eq(t, "password in the state", cf.h.attr(state, "founder_password"), "a-new-unit-test-passphrase")
}

func TestDeleteUnregistersWithTheConfirmationCode(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	state := cf.h.mustCreate(cf.plan(kv("modes", "+nt")))

	cf.irc.resetCommands()
	warnings, errs := cf.h.delete(state)
	if errs != "" || warnings != "" {
		t.Fatalf("delete: errors %q, warnings %q", errs, warnings)
	}
	cf.checkCounts(cf.irc.commands(), []lineCount{
		{"CS UNREGISTER #iot", 1},
		{"CS UNREGISTER #iot " + fakeConfirmCode, 1}, // the code from the server's answer
	})
	if cf.irc.isRegistered(chanName) {
		t.Error("the channel is still registered")
	}

	// Already unregistered: nothing left to do, and not an error.
	if _, errs := cf.h.delete(state); errs != "" {
		t.Errorf("deleting a channel that is not registered must not fail: %s", errs)
	}
}

func TestImportThenApplyTakesOverTheChannel(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	cf.irc.preRegister(chanName, chanFounder)

	imported, errs := cf.h.importState(chanName)
	if errs != "" {
		t.Fatal(errs)
	}
	eq(t, "id", cf.h.attr(imported, "id"), chanName)
	eq(t, "name", cf.h.attr(imported, "name"), chanName)

	// The refresh after the import has no password: it asks the HTTP API only.
	state := cf.h.mustRead(imported)
	eq(t, "founder from the owner", cf.h.attr(state, "founder"), chanFounder)
	eq(t, "registered_at", cf.h.attr(state, "registered_at"), fakeIRCRegisteredAt)
	eq(t, "founder_password", cf.h.attr(state, "founder_password"), nil)
	eq(t, "logins", cf.irc.connections(), 0)

	// The configuration then brings the password and the modes; what is sent
	// is the difference to the server, which the state does not know.
	state = cf.h.mustUpdate(cf.planFrom(state, kv(
		"founder_password", testPassword,
		"modes", "+nt",
		"account_modes", tfStrings(map[string]string{"bot-hermes": "o"}),
	)), state)
	lines := cf.irc.commands()
	cf.checkCounts(lines, []lineCount{{"MODE #iot -C", 1}, {"CS AMODE #iot +o bot-hermes", 1}})
	eq(t, "REGISTER lines", countPrefix(lines, "CS REGISTER"), 0)
	eq(t, "server modes", cf.irc.flagsOf(t, chanName), "+nt")
	eq(t, "password in the state", cf.h.attr(state, "founder_password"), testPassword)

	if _, errs := cf.h.importState("iot"); errs == "" {
		t.Error("an import id without # must be refused")
	}
}

func TestACommandTheServerDoesNotAnswerTimesOut(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	cf.client.irc.timeout = time.Second
	cf.irc.muteChanServ("REGISTER")

	start := time.Now()
	_, errs := cf.h.create(cf.plan(nil))
	if !strings.Contains(errs, "did not answer within") {
		t.Errorf("the error should say the server did not answer: %s", errs)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("the timeout took %s", took)
	}
	if strings.Contains(errs, "is registered but is not in the Terraform state") {
		t.Errorf("nothing was registered, the error must not say so: %s", errs)
	}
}

func TestAFailedLoginIsReportedWithoutThePassword(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	cf.irc.makeHostile()

	_, errs := cf.h.create(cf.plan(kv("founder_password", wrongPassword)))
	for _, want := range []string{"logging in", chanFounder, "founder_password"} {
		if !strings.Contains(errs, want) {
			t.Errorf("the error does not contain %q: %s", want, errs)
		}
	}
	if strings.Contains(errs, wrongPassword) {
		t.Errorf("the error contains the password: %s", errs)
	}
	if cf.irc.isRegistered(chanName) {
		t.Error("a failed login registered the channel")
	}
}

func TestWithoutAnIRCAddressTheChannelNeedsOne(t *testing.T) {
	cf := newChanFixture(t, context.Background())
	cf.client.irc = nil

	_, errs := cf.h.create(cf.plan(nil))
	if !strings.Contains(errs, "irc_address") || !strings.Contains(errs, envIRCAddress) {
		t.Errorf("the error must name irc_address and %s: %s", envIRCAddress, errs)
	}
	eq(t, "logins", cf.irc.connections(), 0)
}

// The founder's password reaches neither a log line nor an error text, not even
// when the server echoes it back.
func TestFounderPasswordReachesNeitherLogsNorErrors(t *testing.T) {
	var logs bytes.Buffer
	ctx := tflogtest.RootLogger(context.Background(), &logs)
	cf := newChanFixture(t, ctx)

	// A whole life: create, refresh, update, delete.
	state := cf.h.mustCreate(cf.plan(kv(
		"modes", "+nt",
		"account_modes", tfStrings(map[string]string{"bot-hermes": "o"}),
	)))
	cf.h.mustRead(state)
	state = cf.h.mustUpdate(cf.planFrom(state, kv("modes", "+mnt")), state)
	if _, errs := cf.h.delete(state); errs != "" {
		t.Fatalf("delete: %s", errs)
	}

	// Failures: a wrong password with a server that echoes it, a server that
	// does not answer, an unreachable server.
	var texts []string
	cf.irc.makeHostile()
	_, errs := cf.h.create(cf.plan(kv("founder_password", wrongPassword)))
	texts = append(texts, errs)
	cf.irc.muteChanServ("REGISTER")
	cf.client.irc.timeout = 500 * time.Millisecond
	_, errs = cf.h.create(cf.plan(nil))
	texts = append(texts, errs)
	cf.client.irc = &ircConfig{address: "127.0.0.1:1", insecureSkipVerify: true, timeout: time.Second}
	_, errs = cf.h.create(cf.plan(nil))
	texts = append(texts, errs)

	secrets := []string{testPassword, wrongPassword}
	for _, text := range texts {
		if text == "" {
			t.Error("an expected failure gave no error text")
		}
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("an error text contains %q: %s", secret, text)
			}
		}
	}
	if !strings.Contains(logs.String(), "IRC command") {
		t.Fatalf("the test captured no IRC log line, so it proves nothing: %q", logs.String())
	}
	for _, secret := range secrets {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log contains %q:\n%s", secret, logs.String())
		}
	}
	// The SASL payload carries the password in base64: not in the log either.
	if strings.Contains(logs.String(), "AUTHENTICATE") {
		t.Errorf("the log has an AUTHENTICATE line:\n%s", logs.String())
	}
}

func TestCheckModes(t *testing.T) {
	for _, ok := range []string{"+nt", "+n", "+Cnt", "+CEMRUimnstu"} {
		if err := checkModes(ok); err != nil {
			t.Errorf("checkModes(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "+", "nt", "-nt", "+tn", "+nn", "+k", "+b", "+o", "+n t", "+nt-C"} {
		if err := checkModes(bad); err == nil {
			t.Errorf("checkModes(%q) = nil, want an error", bad)
		}
	}
	if err := checkModes("+tn"); err == nil || !strings.Contains(err.Error(), "+nt") {
		t.Errorf("the error for +tn should show the form +nt: %v", err)
	}
}

func TestDiffModes(t *testing.T) {
	add, remove := diffModes(channelFlagSet("Cnt"), channelFlagSet("mnt"))
	eq(t, "add", add, "m")
	eq(t, "remove", remove, "C")
	// A mode with an argument is not managed: it is neither added nor removed.
	add, remove = diffModes(channelFlagSet("kntl"), channelFlagSet("nt"))
	eq(t, "add", add, "")
	eq(t, "remove", remove, "")
	eq(t, "canonical form", canonicalModes(channelFlagSet("tnC")), "+Cnt")
}

func TestDiffAccountModes(t *testing.T) {
	type tcase struct {
		name string
		have map[string]string
		want map[string]string
		out  []amodeChange
	}
	cases := []tcase{
		{"nothing wanted, only the founder", map[string]string{"bot-hermes": "q"}, map[string]string{}, nil},
		{"add", map[string]string{"bot-hermes": "q"}, map[string]string{"cores3": "v"}, []amodeChange{{"cores3", "+v"}}},
		{"replace the mode", map[string]string{"cores3": "o"}, map[string]string{"cores3": "v"}, []amodeChange{{"cores3", "+v"}}},
		{"remove", map[string]string{"bot-hermes": "q", "cores3": "v"}, map[string]string{}, []amodeChange{{"cores3", "-v"}}},
		{"as configured", map[string]string{"cores3": "v"}, map[string]string{"cores3": "v"}, nil},
		{"upper case in the configuration", map[string]string{"cores3": "v"}, map[string]string{"Cores3": "v"}, nil},
		{"new account keeps its spelling", map[string]string{}, map[string]string{"Cores3": "v"}, []amodeChange{{"Cores3", "+v"}}},
		{"founder back to +q", map[string]string{"bot-hermes": "o"}, map[string]string{}, []amodeChange{{"bot-hermes", "+q"}}},
		{"founder with its own mode", map[string]string{"bot-hermes": "o"}, map[string]string{"bot-hermes": "o"}, nil},
	}
	for _, tc := range cases {
		got := diffAccountModes("bot-hermes", tc.have, tc.want)
		if !slices.Equal(got, tc.out) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.out)
		}
	}
}

func TestStateAccountModes(t *testing.T) {
	have := map[string]string{"bot-hermes": "q", "cores3": "v"}
	got := stateAccountModes(have, "bot-hermes", nil)
	if len(got) != 1 || got["cores3"] != "v" {
		t.Errorf("the founder's +q must be left out: %v", got)
	}
	got = stateAccountModes(have, "bot-hermes", map[string]string{"Cores3": "v"})
	if len(got) != 1 || got["Cores3"] != "v" {
		t.Errorf("an account keeps the spelling of the configuration: %v", got)
	}
	got = stateAccountModes(map[string]string{"bot-hermes": "o"}, "bot-hermes", map[string]string{"bot-hermes": "o"})
	if len(got) != 1 || got["bot-hermes"] != "o" {
		t.Errorf("a managed founder is reported: %v", got)
	}
}

func TestIRCAddress(t *testing.T) {
	for _, ok := range []string{"irc.example.com:6697", " 127.0.0.1:6697 ", "[::1]:6697"} {
		if _, err := ircAddress(ok); err != nil {
			t.Errorf("ircAddress(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "irc.example.com", ":6697", "irc.example.com:", "irc.example.com:0", "irc.example.com:http", "irc.example.com:70000", "ircs://irc.example.com:6697"} {
		if _, err := ircAddress(bad); err == nil {
			t.Errorf("ircAddress(%q) = nil, want an error", bad)
		}
	}
}
