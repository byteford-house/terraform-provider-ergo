package provider

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"maps"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ergochat/irc-go/ircmsg"
)

// fakeIRC is an in-process IRC server (TLS, SASL PLAIN, JOIN, MODE and the
// ChanServ commands the provider uses) that answers the way Ergo v2.19.3 does:
// the texts are the ones of irc/chanserv.go. It records every command a client
// sends, so a test can say exactly what the provider did.
//
// It is a stand-in for the parts of Ergo the provider talks to, not an IRC
// server: one channel member is enough, nothing is relayed to anybody else.
type fakeIRC struct {
	ln net.Listener

	mu       sync.Mutex
	accounts map[string]string       // account (lower case) -> password
	channels map[string]*fakeChannel // channel (lower case) -> channel
	lines    []string                // what clients sent after connecting, in order, without secrets
	conns    int
	mute     map[string]bool // ChanServ subcommands that get no answer
	hostile  bool            // a failed login is answered with the password the client sent
	hangsUp  bool            // the login is cut short: the hangup lines are sent, then the connection is closed
	hangup   []string        // what the server says before hanging up; "{password}" is the one the client sent
}

type fakeChannel struct {
	name         string
	registered   bool
	founder      string
	registeredAt string
	flags        map[rune]bool
	amodes       map[string]string // account (lower case) -> mode letter
	ops          map[*fakeIRCConn]bool
	members      map[*fakeIRCConn]bool
}

type fakeIRCConn struct {
	srv     *fakeIRC
	c       net.Conn
	nick    string
	account string
	pass    string // what the client sent in SASL, for the lines that echo it
}

// fakeConfirmCode is the code the fake asks for in CS UNREGISTER.
const fakeConfirmCode = "K7Q2M"

// fakeIRCRegisteredAt is the registration time the fake reports (/v1/list).
const fakeIRCRegisteredAt = "2026-12-29T11:00:00.000Z"

func fakeCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "fake.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"fake.test"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func newFakeIRC(t *testing.T) *fakeIRC {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{fakeCertificate(t)}})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIRC{
		ln:       ln,
		accounts: map[string]string{},
		channels: map[string]*fakeChannel{},
		mute:     map[string]bool{},
	}
	t.Cleanup(func() { _ = ln.Close() })
	go f.serve()
	return f
}

// config is how the provider reaches the fake. The certificate is self-signed,
// so the check is off, as irc_insecure_skip_verify does it in the acceptance tests.
func (f *fakeIRC) config() *ircConfig {
	return &ircConfig{address: f.ln.Addr().String(), insecureSkipVerify: true, timeout: 5 * time.Second}
}

func (f *fakeIRC) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns++
		f.mu.Unlock()
		go (&fakeIRCConn{srv: f, c: c}).run()
	}
}

func (f *fakeIRC) addAccount(name, password string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[strings.ToLower(name)] = password
}

// commands returns the lines the clients sent since the last reset.
func (f *fakeIRC) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.lines)
}

func (f *fakeIRC) resetCommands() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines = nil
}

func (f *fakeIRC) connections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conns
}

// muteChanServ makes ChanServ ignore the subcommand (for example "REGISTER").
func (f *fakeIRC) muteChanServ(sub string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mute[strings.ToUpper(sub)] = true
}

// makeHostile makes a failed login answer with the password the client sent.
func (f *fakeIRC) makeHostile() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostile = true
}

// hangUpDuringLogin makes the fake hang up in the middle of the login, as a server
// does that throttles or bans a client: once SASL has succeeded, at the end of
// the capability negotiation, it sends the lines (raw IRC lines, without the
// line ending; "{password}" is replaced by the password the client sent) and
// closes the connection instead of sending the welcome. No lines is a silent
// hang-up.
func (f *fakeIRC) hangUpDuringLogin(lines ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hangsUp = true
	f.hangup = lines
}

func newFakeChannel(name string) *fakeChannel {
	return &fakeChannel{
		name:    name,
		flags:   map[rune]bool{'n': true, 't': true, 'C': true}, // channels.default-modes: +ntC
		amodes:  map[string]string{},
		ops:     map[*fakeIRCConn]bool{},
		members: map[*fakeIRCConn]bool{},
	}
}

// preRegister makes the channel exist, registered to founder, with nobody in it.
func (f *fakeIRC) preRegister(name, founder string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := newFakeChannel(name)
	ch.registered = true
	ch.founder = strings.ToLower(founder)
	ch.registeredAt = fakeIRCRegisteredAt
	ch.amodes[ch.founder] = "q"
	f.channels[strings.ToLower(name)] = ch
}

// with runs fn on the channel under the lock; the channel must exist.
func (f *fakeIRC) with(t *testing.T, name string, fn func(*fakeChannel)) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := f.channels[strings.ToLower(name)]
	if ch == nil {
		t.Fatalf("the fake server has no channel %s", name)
	}
	fn(ch)
}

func flagString(flags map[rune]bool) string { return canonicalModes(flags) }

// flagsOf is the channel's modes as the server would report them, "+nt".
func (f *fakeIRC) flagsOf(t *testing.T, name string) (flags string) {
	f.with(t, name, func(ch *fakeChannel) { flags = flagString(ch.flags) })
	return flags
}

func (f *fakeIRC) amodesOf(t *testing.T, name string) (m map[string]string) {
	f.with(t, name, func(ch *fakeChannel) { m = maps.Clone(ch.amodes) })
	return m
}

func (f *fakeIRC) isRegistered(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := f.channels[strings.ToLower(name)]
	return ch != nil && ch.registered
}

// listing is the channel list of POST /v1/list.
func (f *fakeIRC) listing() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []map[string]any{}
	for _, key := range slices.Sorted(maps.Keys(f.channels)) {
		ch := f.channels[key]
		item := map[string]any{"name": ch.name, "registered": ch.registered, "userCount": len(ch.members)}
		if ch.registered {
			item["owner"] = ch.founder
			item["registeredAt"] = ch.registeredAt
		}
		out = append(out, item)
	}
	return out
}

func (fc *fakeIRCConn) write(format string, args ...any) {
	_, _ = fmt.Fprintf(fc.c, format+"\r\n", args...)
}

func (fc *fakeIRCConn) run() {
	defer fc.leave()
	r := bufio.NewReader(fc.c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		msg, err := ircmsg.ParseLine(strings.TrimRight(line, "\r\n"))
		if err != nil {
			continue
		}
		fc.srv.mu.Lock()
		quit := fc.handle(msg)
		fc.srv.mu.Unlock()
		if quit {
			return
		}
	}
}

// leave runs when the connection ends: the client leaves its channels, and a
// channel that is not registered goes away with its last member.
func (fc *fakeIRCConn) leave() {
	_ = fc.c.Close()
	f := fc.srv
	f.mu.Lock()
	defer f.mu.Unlock()
	for key, ch := range f.channels {
		delete(ch.members, fc)
		delete(ch.ops, fc)
		if !ch.registered && len(ch.members) == 0 {
			delete(f.channels, key)
		}
	}
}

// handle runs one client line, with the server locked, and reports whether the
// connection is done.
func (fc *fakeIRCConn) handle(msg ircmsg.Message) (quit bool) {
	f := fc.srv
	cmd := strings.ToUpper(msg.Command)
	// A SASL payload holds the password: only the fact that it came is recorded.
	if cmd == "AUTHENTICATE" && len(msg.Params) > 0 && msg.Params[0] != "PLAIN" {
		f.lines = append(f.lines, "AUTHENTICATE <payload>")
	} else if cmd != "PING" {
		f.lines = append(f.lines, strings.TrimSpace(cmd+" "+strings.Join(msg.Params, " ")))
	}

	switch cmd {
	case "CAP":
		if len(msg.Params) == 0 {
			return false
		}
		switch strings.ToUpper(msg.Params[0]) {
		case "LS":
			fc.write(":fake.test CAP * LS :sasl")
		case "REQ":
			fc.write(":fake.test CAP * ACK :%s", msg.Params[len(msg.Params)-1])
		case "END":
			if f.hangsUp {
				for _, line := range f.hangup {
					fc.write("%s", strings.ReplaceAll(line, "{password}", fc.pass))
				}
				return true
			}
			fc.write(":fake.test 001 %s :Welcome to the fake network", fc.nick)
			fc.write(":fake.test 005 %s CHANTYPES=# :are supported by this server", fc.nick)
			fc.write(":fake.test 376 %s :End of /MOTD command", fc.nick)
		}
	case "NICK":
		if len(msg.Params) > 0 {
			fc.nick = msg.Params[0]
		}
	case "AUTHENTICATE":
		fc.authenticate(msg.Params)
	case "PING":
		fc.write(":fake.test PONG fake.test :%s", msg.Params[len(msg.Params)-1])
	case "QUIT":
		fc.write("ERROR :Closing Link: fake.test (Quit)")
		return true
	case "JOIN":
		fc.join(msg.Params[0])
	case "MODE":
		fc.mode(msg.Params)
	case "CS":
		fc.chanServ(msg.Params)
	}
	return false
}

func (fc *fakeIRCConn) authenticate(params []string) {
	f := fc.srv
	if len(params) == 0 {
		return
	}
	if params[0] == "PLAIN" {
		fc.write("AUTHENTICATE +")
		return
	}
	raw, err := base64.StdEncoding.DecodeString(params[0])
	parts := strings.Split(string(raw), "\x00")
	if err != nil || len(parts) != 3 || parts[2] == "" || f.accounts[strings.ToLower(parts[1])] != parts[2] {
		text := "SASL authentication failed"
		if f.hostile && len(parts) == 3 {
			text += " (password " + parts[2] + ")" // the worst a server could do
		}
		fc.write(":fake.test 904 %s :%s", nickOrStar(fc.nick), text)
		return
	}
	fc.account = strings.ToLower(parts[1])
	fc.pass = parts[2]
	fc.write(":fake.test 900 %s %s!terraform@fake %s :You are now logged in as %s", fc.nick, fc.nick, fc.account, fc.account)
	fc.write(":fake.test 903 %s :SASL authentication successful", fc.nick)
}

func nickOrStar(nick string) string {
	if nick == "" {
		return "*"
	}
	return nick
}

func (fc *fakeIRCConn) join(name string) {
	f := fc.srv
	key := strings.ToLower(name)
	ch := f.channels[key]
	created := ch == nil
	if created {
		ch = newFakeChannel(name)
		f.channels[key] = ch
	}
	ch.members[fc] = true
	// The first user of a new channel is an operator; later, the persistent modes decide.
	if created || slices.Contains([]string{"q", "a", "o"}, ch.amodes[fc.account]) {
		ch.ops[fc] = true
	}
	fc.write(":%s!terraform@fake JOIN %s", fc.nick, ch.name)
}

func (fc *fakeIRCConn) mode(params []string) {
	f := fc.srv
	ch := f.channels[strings.ToLower(params[0])]
	if ch == nil {
		fc.write(":fake.test 403 %s %s :No such channel", fc.nick, params[0])
		return
	}
	if len(params) == 1 {
		fc.write(":fake.test 324 %s %s %s", fc.nick, ch.name, flagString(ch.flags))
		return
	}
	if !ch.ops[fc] {
		fc.write(":fake.test 482 %s %s :You're not a channel operator", fc.nick, ch.name)
		return
	}
	add := true
	var applied strings.Builder
	for _, r := range params[1] {
		switch {
		case r == '+' || r == '-':
			add = r == '+'
			continue
		case !strings.ContainsRune(managedChannelModes, r):
			fc.write(":fake.test 472 %s %c :is an unknown mode character to me", fc.nick, r)
			continue
		}
		if ch.flags[r] != add {
			if add {
				ch.flags[r] = true
			} else {
				delete(ch.flags, r)
			}
			applied.WriteString(map[bool]string{true: "+", false: "-"}[add] + string(r))
		}
	}
	if applied.Len() > 0 {
		fc.write(":%s!terraform@fake MODE %s %s", fc.nick, ch.name, applied.String())
	}
}

func (fc *fakeIRCConn) notice(format string, args ...any) {
	fc.write(":ChanServ!ChanServ@localhost NOTICE %s :%s", fc.nick, fmt.Sprintf(format, args...))
}

func (fc *fakeIRCConn) chanServ(params []string) {
	f := fc.srv
	if len(params) < 2 {
		return
	}
	sub := strings.ToUpper(params[0])
	if f.mute[sub] {
		return
	}
	name := params[1]
	ch := f.channels[strings.ToLower(name)]
	switch sub {
	case "REGISTER":
		switch {
		case ch == nil:
			fc.notice("No such channel")
		case !ch.ops[fc]:
			fc.notice("You must be an oper on the channel to register it")
		case ch.registered:
			fc.notice("Channel is already registered")
		default:
			ch.registered = true
			ch.founder = fc.account
			ch.registeredAt = fakeIRCRegisteredAt
			ch.amodes[fc.account] = "q"
			fc.notice("Channel %s successfully registered", name)
		}
	case "AMODE":
		fc.amode(ch, name, params[2:])
	case "UNREGISTER":
		switch {
		case ch == nil:
			fc.notice("No such channel")
		case !ch.registered:
			fc.notice("That channel is not registered")
		case ch.founder != fc.account:
			fc.notice("Insufficient privileges")
		case len(params) < 3 || params[2] != fakeConfirmCode:
			fc.notice("\x02Warning: unregistering this channel will remove all stored channel attributes.\x02")
			fc.notice("To confirm, run this command: /CS UNREGISTER %s %s", strings.ToLower(name), fakeConfirmCode)
		default:
			ch.registered = false
			ch.founder = ""
			ch.registeredAt = ""
			ch.amodes = map[string]string{}
			fc.notice("Channel %s is now unregistered", strings.ToLower(name))
		}
	}
}

func (fc *fakeIRCConn) amode(ch *fakeChannel, name string, change []string) {
	f := fc.srv
	switch {
	case ch == nil:
		fc.notice("Channel does not exist")
		return
	case !ch.registered:
		fc.notice("Channel is not registered")
		return
	case ch.founder != fc.account:
		fc.notice("Insufficient privileges")
		return
	}
	if len(change) == 0 { // the list
		fc.notice("Channel %s has %d persistent modes set", name, len(ch.amodes))
		for _, account := range slices.Sorted(maps.Keys(ch.amodes)) {
			fc.notice("Account %s receives mode +%s", account, ch.amodes[account])
		}
		return
	}
	if len(change) != 2 || len(change[0]) != 2 || !strings.ContainsAny(change[0][:1], "+-") || !strings.ContainsAny(change[0][1:], "qaohv") {
		fc.notice("Invalid mode change")
		return
	}
	account := strings.ToLower(change[1])
	sign, mode := change[0][:1], change[0][1:]
	switch {
	case sign == "+" && f.accounts[account] == "":
		fc.notice("Account does not exist")
	case sign == "+" && ch.amodes[account] != mode:
		ch.amodes[account] = mode
		fc.notice("Successfully set persistent mode +%s on %s", mode, account)
	case sign == "-" && ch.amodes[account] == mode:
		delete(ch.amodes, account)
		fc.notice("Successfully set persistent mode -%s on %s", mode, account)
	default:
		fc.notice("No changes were made")
	}
}
