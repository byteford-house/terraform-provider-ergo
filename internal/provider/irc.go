package provider

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ergochat/irc-go/ircevent"
	"github.com/ergochat/irc-go/ircmsg"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// The HTTP API of Ergo has no channel route, so channels are managed the way
// a person does it: log in over TLS with SASL PLAIN as the founder account and
// talk to ChanServ. This file is the whole IRC side. The client library is
// github.com/ergochat/irc-go/ircevent, the one Ergo itself uses.
//
// Everything the code waits for is listed here with the place in the Ergo
// source (tag v2.19.3, irc/...) it was read from. ChanServ answers every
// command with NOTICEs whose English text is hard-coded in irc/chanserv.go;
// the provider matches that text, so it only works with the server's default
// language (languages.default: en) and needs a new Ergo release re-checked.
//
//	JOIN                         no answer is awaited. The next command is
//	                             handled after it (one client, commands run in
//	                             order); a refusal (473, 474, 477, ...) is an
//	                             error numeric that the next wait reports.
//	MODE <channel>               RPL_CHANNELMODEIS "324 <nick> <channel> <+modes> [args]",
//	                             sent for an empty change list by
//	                             (*Channel).ApplyChannelModeChanges in irc/modes.go.
//	MODE <channel> <changes>     no answer is awaited (a no-op change is silent);
//	                             the change is read back with MODE <channel>.
//	                             ERR_CHANOPRIVSNEEDED 482 and ERR_UNKNOWNMODE 472
//	                             come from irc/modes.go and irc/handlers.go (cmodeHandler).
//	CS REGISTER <channel>        csRegisterHandler, irc/chanserv.go: one NOTICE,
//	                             "Channel <channel> successfully registered" or an
//	                             error text ("Channel is already registered" is
//	                             errChannelAlreadyRegistered of irc/errors.go).
//	CS AMODE <channel>           csAmodeHandler, irc/chanserv.go: lists with
//	                             "Channel <channel> has <n> persistent modes set"
//	                             and then n lines "Account <name> receives mode +<m>".
//	                             (The word LIST is not accepted: the mode string
//	                             is parsed as mode letters, modes.ParseChannelModeChanges.)
//	CS AMODE <channel> +m <acct> one NOTICE: "Successfully set persistent mode +m on <acct>"
//	                             or "No changes were made" (same handler).
//	CS UNREGISTER <channel>      csUnregisterHandler, irc/chanserv.go: without the
//	                             confirmation code it answers with a warning NOTICE
//	                             and "To confirm, run this command: /CS UNREGISTER
//	                             <channel> <code>"; with the code, "Channel <channel>
//	                             is now unregistered".
//	AUTHENTICATE / 903 / 904     handled inside ircevent (irc_sasl.go).
//	PING <token>                 answered with PONG <token>; used to wait until
//	                             the registration traffic has been read.
//	login dropped by the server  ircevent only says "Disconnected by server". The
//	                             last ERROR, FAIL, 4xx/5xx numeric and server
//	                             NOTICE lines seen while logging in (loginLog) are
//	                             appended to that error, scrubbed, as "The server
//	                             said: ...".

const (
	// ircCommandTimeout is how long one command may take to be answered.
	ircCommandTimeout = 10 * time.Second
	ircQueueSize      = 4096
	chanServ          = "ChanServ"
)

var (
	errChannelAlreadyRegistered = errors.New("the channel is already registered")
	errChannelNotRegistered     = errors.New("the channel is not registered")
)

var (
	amodeHeaderRE = regexp.MustCompile(`^Channel \S+ has (\d+) persistent modes set$`)
	amodeEntryRE  = regexp.MustCompile(`^Account (\S+) receives mode \+(\S)$`)
)

// ircConfig is how to reach the IRC side of the server.
type ircConfig struct {
	address            string        // host:port of a TLS listener
	insecureSkipVerify bool          // turns the certificate check off; tests only
	timeout            time.Duration // time one command may take; zero means ircCommandTimeout
}

func (c *ircConfig) commandTimeout() time.Duration {
	if c.timeout > 0 {
		return c.timeout
	}
	return ircCommandTimeout
}

// ircAddress checks the configured host:port.
func ircAddress(address string) (string, error) {
	address = strings.TrimSpace(address)
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return "", errors.New("irc_address must be host:port, for example irc.example.com:6697")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", errors.New("irc_address has no valid port; it must be host:port, for example irc.example.com:6697")
	}
	return address, nil
}

// tfLogWriter hands the log lines of the IRC library to the provider log,
// scrubbed. The library logs nothing about its traffic unless Debug is set,
// which it is not; this is for its error lines.
type tfLogWriter struct {
	ctx     context.Context
	secrets []string
}

func (w tfLogWriter) Write(p []byte) (int, error) {
	tflog.Debug(w.ctx, "IRC client: "+scrub(strings.TrimSpace(string(p)), w.secrets...))
	return len(p), nil
}

// loginLinesKept is how many lines of the login loginLog keeps.
const loginLinesKept = 5

// loginLog remembers the last lines the server sent while the login ran that
// say why it may fail: ERROR, FAIL, error numerics and the server's own
// NOTICEs. ircevent only reports "Disconnected by server" when the server
// closes the connection, so without this the reason is lost. The library calls
// observe from its read goroutine; connectError reads from another.
type loginLog struct {
	mu      sync.Mutex
	lines   []string // oldest first, at most loginLinesKept
	stopped bool     // the login is over: later lines are not the reason of a failure
}

func (l *loginLog) observe(m ircmsg.Message) {
	line, ok := loginLine(m)
	if !ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	l.lines = append(l.lines, line)
	if len(l.lines) > loginLinesKept {
		l.lines = l.lines[len(l.lines)-loginLinesKept:]
	}
}

func (l *loginLog) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = true
}

// said is what the server said, scrubbed, as "ERROR :text / 465 :text"; empty
// when it said nothing that matters.
func (l *loginLog) said(secrets []string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := make([]string, 0, len(l.lines))
	for _, line := range l.lines {
		// Control characters go first: a password with one inside must still be found.
		lines = append(lines, scrub(plainText(line), secrets...))
	}
	return strings.Join(lines, " / ")
}

// loginLine is the line to remember for m, "COMMAND :text", if it is one.
func loginLine(m ircmsg.Message) (string, bool) {
	switch {
	case m.Command == "ERROR" || m.Command == "FAIL":
		return m.Command + " :" + strings.Join(m.Params, " "), true
	case isErrorNumeric(m.Command):
		return m.Command + " :" + numericText(m), true
	case m.Command == "NOTICE" && !strings.Contains(m.Source, "!") && len(m.Params) > 0:
		// A NOTICE from the server itself (no nick!user@host source), e.g. a throttle message.
		return m.Command + " :" + m.Params[len(m.Params)-1], true
	}
	return "", false
}

// ircSession is one logged-in connection. It is used by one goroutine.
type ircSession struct {
	conn     *ircevent.Connection
	login    *loginLog
	raw      net.Conn
	msgs     chan ircmsg.Message
	lost     chan struct{}
	lostOnce sync.Once
	timeout  time.Duration
	secrets  []string
}

// dialIRC connects over TLS and logs in with SASL PLAIN. The password is only
// ever handed to the library for that; it is not logged and not part of any
// error text.
func dialIRC(ctx context.Context, cfg *ircConfig, account, password string) (*ircSession, error) {
	s := &ircSession{
		login:   &loginLog{},
		msgs:    make(chan ircmsg.Message, ircQueueSize),
		lost:    make(chan struct{}),
		timeout: cfg.commandTimeout(),
		secrets: []string{password},
	}
	conn := &ircevent.Connection{}
	conn.Server = cfg.address
	// Ergo's accounts.nick-reservation.force-nick-equals-account is on in the
	// default config: the account name is the one nick that works.
	conn.Nick = account
	conn.User = "terraform"
	conn.RealName = "terraform-provider-ergo"
	conn.UseTLS = true
	conn.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	conn.TLSConfig.InsecureSkipVerify = cfg.insecureSkipVerify //nolint:gosec // only when irc_insecure_skip_verify is set
	conn.UseSASL = true
	conn.SASLMech = "PLAIN"
	conn.SASLLogin = account
	conn.SASLPassword = password
	conn.Timeout = s.timeout
	conn.QuitMessage = "terraform-provider-ergo"
	conn.Log = log.New(tfLogWriter{ctx: ctx, secrets: s.secrets}, "", 0)
	// Keep the plain socket, so that it can be closed whatever the server does.
	conn.DialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(dialCtx, network, addr)
		if err == nil {
			s.raw = c
		}
		return c, err
	}
	s.conn = conn
	tflog.Debug(ctx, "connecting to the Ergo IRC server", map[string]any{"address": cfg.address, "account": account})
	// Before Connect: when the server drops the login, Connect returns only
	// ServerDisconnected, and the library has run its raw callbacks for every
	// line it read before it noticed the hang-up.
	s.conn.AddRawCallback(func(_ string, m ircmsg.Message, err error) {
		if err == nil {
			s.login.observe(m)
		}
	})
	if err := s.conn.Connect(); err != nil {
		s.closeSocket()
		return nil, s.connectError(cfg, account, err)
	}
	s.login.stop()
	s.conn.AddRawCallback(func(_ string, m ircmsg.Message, err error) {
		if err != nil {
			return
		}
		select {
		case s.msgs <- m:
		default: // the queue holds thousands of lines; this is a runaway server
		}
	})
	s.conn.AddDisconnectCallback(func(ircmsg.Message) {
		s.lostOnce.Do(func() { close(s.lost) })
	})

	// Connect returns when the registration is complete, but the library has
	// not yet run the raw callback for its last lines. Wait for the answer to a
	// PING, so that nothing of the registration is mistaken for an answer.
	if err := s.sync(ctx); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *ircSession) connectError(cfg *ircConfig, account string, err error) error {
	msg := scrub(err.Error(), s.secrets...)
	hint := ""
	switch {
	case strings.HasPrefix(msg, "904") || strings.Contains(msg, "SASL"):
		hint = " Check founder and founder_password: the founder must be a registered account, and it logs in with SASL PLAIN."
	case strings.Contains(msg, "x509:"):
		hint = " The server's certificate is not trusted; for a self-signed certificate (tests only) set irc_insecure_skip_verify."
	}
	said := ""
	if text := s.login.said(s.secrets); text != "" {
		said = " The server said: " + text
	}
	return fmt.Errorf("logging in to the Ergo IRC server %s as %q failed: %s.%s%s", cfg.address, account, msg, hint, said)
}

func (s *ircSession) closeSocket() {
	if s.raw != nil {
		_ = s.raw.Close()
	}
}

// close says QUIT, waits for the server to hang up (at most one command
// timeout) and closes the socket.
func (s *ircSession) close() {
	s.conn.Quit()
	timer := time.NewTimer(s.timeout)
	defer timer.Stop()
	select {
	case <-s.lost:
	case <-timer.C:
	}
	s.closeSocket()
}

// send sends one command. Only channel names, account names and mode strings
// pass through here, never a secret (the password is sent by the library, as
// SASL), so the whole line is logged.
func (s *ircSession) send(ctx context.Context, command string, params ...string) error {
	tflog.Debug(ctx, "IRC command", map[string]any{"line": strings.TrimSpace(command + " " + strings.Join(params, " "))})
	if err := s.conn.Send(command, params...); err != nil {
		return fmt.Errorf("sending %s: %s", command, scrub(err.Error(), s.secrets...))
	}
	return nil
}

// await reads lines until handle reports that it is done, or fails, or the
// command timeout runs out.
func (s *ircSession) await(ctx context.Context, what string, handle func(ircmsg.Message) (bool, error)) error {
	timer := time.NewTimer(s.timeout)
	defer timer.Stop()
	for {
		select {
		case m := <-s.msgs:
			done, err := handle(m)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
		case <-timer.C:
			return fmt.Errorf("%s: the server did not answer within %s", what, s.timeout)
		case <-s.lost:
			return fmt.Errorf("%s: the server closed the connection", what)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// exchange sends a command and feeds the lines that follow to handle. An
// error numeric (4xx, 5xx), ERROR or FAIL line ends the wait with an error.
func (s *ircSession) exchange(ctx context.Context, handle func(ircmsg.Message) (bool, error), command string, params ...string) error {
	if err := s.send(ctx, command, params...); err != nil {
		return err
	}
	return s.await(ctx, command, func(m ircmsg.Message) (bool, error) {
		if err := serverError(m); err != nil {
			return false, err
		}
		return handle(m)
	})
}

func (s *ircSession) sync(ctx context.Context) error {
	const token = "tfergo-sync"
	if err := s.send(ctx, "PING", token); err != nil {
		return err
	}
	return s.await(ctx, "PING", func(m ircmsg.Message) (bool, error) {
		return m.Command == "PONG" && len(m.Params) > 0 && m.Params[len(m.Params)-1] == token, nil
	})
}

// serverError turns a line that reports a failure into an error.
func serverError(m ircmsg.Message) error {
	switch {
	case m.Command == "ERROR" || m.Command == "FAIL":
		return fmt.Errorf("the server reported: %s %s", m.Command, plainText(strings.Join(m.Params, " ")))
	case isErrorNumeric(m.Command):
		return fmt.Errorf("the server answered %s: %s", m.Command, plainText(numericText(m)))
	}
	return nil
}

// isErrorNumeric reports whether the command is a 4xx or 5xx numeric.
func isErrorNumeric(command string) bool {
	return len(command) == 3 && (command[0] == '4' || command[0] == '5')
}

// numericText is the text of a numeric: the parameters after the target nick.
func numericText(m ircmsg.Message) string {
	if len(m.Params) > 1 {
		return strings.Join(m.Params[1:], " ")
	}
	return ""
}

// plainText drops IRC formatting codes and other control characters.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 {
			return -1
		}
		return r
	}, s)
}

// chanServNotice returns the text of a NOTICE from ChanServ.
func chanServNotice(m ircmsg.Message) (string, bool) {
	if m.Command != "NOTICE" || len(m.Params) < 2 || !strings.EqualFold(m.Nick(), chanServ) {
		return "", false
	}
	return plainText(m.Params[len(m.Params)-1]), true
}

func chanServError(text string) error {
	return fmt.Errorf("ChanServ answered: %s", text)
}

// join joins the channel; the answer is not awaited (see the table above).
func (s *ircSession) join(ctx context.Context, channel string) error {
	return s.send(ctx, "JOIN", channel)
}

// channelModes returns the mode letters of the channel, without the + and
// without the arguments of modes that take one.
func (s *ircSession) channelModes(ctx context.Context, channel string) (string, error) {
	var flags string
	err := s.exchange(ctx, func(m ircmsg.Message) (bool, error) {
		// RPL_CHANNELMODEIS: "<nick> <channel> <+modes> [args...]".
		if m.Command == "324" && len(m.Params) >= 3 && strings.EqualFold(m.Params[1], channel) {
			flags = strings.TrimPrefix(m.Params[2], "+")
			return true, nil
		}
		return false, nil
	}, "MODE", channel)
	return flags, err
}

// changeChannelModes sends MODE <channel> +add-remove and returns the modes
// the channel has afterwards, read back (a change that changes nothing gets no
// answer from the server, so the read is also what the wait ends on).
func (s *ircSession) changeChannelModes(ctx context.Context, channel, add, remove string) (string, error) {
	change := ""
	if add != "" {
		change += "+" + add
	}
	if remove != "" {
		change += "-" + remove
	}
	if err := s.send(ctx, "MODE", channel, change); err != nil {
		return "", err
	}
	return s.channelModes(ctx, channel)
}

// registerChannel runs CS REGISTER. The session must be in the channel and
// have operator status there, which the first user of a new channel has.
func (s *ircSession) registerChannel(ctx context.Context, channel string) error {
	return s.exchange(ctx, func(m ircmsg.Message) (bool, error) {
		text, ok := chanServNotice(m)
		if !ok {
			return false, nil
		}
		switch {
		case strings.HasPrefix(text, "Channel ") && strings.HasSuffix(text, " successfully registered"):
			return true, nil
		case text == "Channel is already registered":
			return false, errChannelAlreadyRegistered
		}
		return false, chanServError(text)
	}, "CS", "REGISTER", channel)
}

// accountModes lists the persistent channel modes (CS AMODE <channel>). The
// keys are account names as the server folds them (lower case); the founder
// is in the list with +q.
func (s *ircSession) accountModes(ctx context.Context, channel string) (map[string]string, error) {
	got := map[string]string{}
	want := -1
	err := s.exchange(ctx, func(m ircmsg.Message) (bool, error) {
		text, ok := chanServNotice(m)
		if !ok {
			return false, nil
		}
		if want < 0 {
			h := amodeHeaderRE.FindStringSubmatch(text)
			if h == nil {
				return false, chanServError(text)
			}
			want, _ = strconv.Atoi(h[1])
			return want == 0, nil
		}
		e := amodeEntryRE.FindStringSubmatch(text)
		if e == nil {
			return false, chanServError(text)
		}
		got[strings.ToLower(e[1])] = e[2]
		return len(got) >= want, nil
	}, "CS", "AMODE", channel)
	return got, err
}

// changeAccountMode runs CS AMODE <channel> <+m|-m> <account>.
func (s *ircSession) changeAccountMode(ctx context.Context, channel, change, account string) error {
	return s.exchange(ctx, func(m ircmsg.Message) (bool, error) {
		text, ok := chanServNotice(m)
		if !ok {
			return false, nil
		}
		if strings.HasPrefix(text, "Successfully set persistent mode") || text == "No changes were made" {
			return true, nil
		}
		return false, chanServError(text)
	}, "CS", "AMODE", channel, change, account)
}

// unregisterChannel runs CS UNREGISTER, which takes two steps: the first
// answers with a confirmation code, the second carries it. A channel that is
// not registered gives errChannelNotRegistered.
func (s *ircSession) unregisterChannel(ctx context.Context, channel string) error {
	code := ""
	err := s.exchange(ctx, func(m ircmsg.Message) (bool, error) {
		text, ok := chanServNotice(m)
		if !ok {
			return false, nil
		}
		const marker = "To confirm, run this command:"
		switch {
		case strings.HasPrefix(text, "Warning:"):
			return false, nil // the line before the code
		case strings.HasPrefix(text, marker):
			if f := strings.Fields(text); len(f) > 0 {
				code = f[len(f)-1]
			}
			return code != "", nil
		case text == "That channel is not registered":
			return false, errChannelNotRegistered
		}
		return false, chanServError(text)
	}, "CS", "UNREGISTER", channel)
	if err != nil {
		return err
	}
	return s.exchange(ctx, func(m ircmsg.Message) (bool, error) {
		text, ok := chanServNotice(m)
		if !ok {
			return false, nil
		}
		if strings.HasPrefix(text, "Channel ") && strings.HasSuffix(text, " is now unregistered") {
			return true, nil
		}
		return false, chanServError(text)
	}, "CS", "UNREGISTER", channel, code)
}
