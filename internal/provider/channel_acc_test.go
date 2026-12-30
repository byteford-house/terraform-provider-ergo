package provider

import (
	"context"
	"fmt"
	"net"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The acceptance tests of ergo_channel need the IRC listener of the throwaway
// Ergo as well: `make testacc` publishes its TLS port (6697, self-signed
// certificate) on 127.0.0.1 and sets ERGO_IRC_ADDRESS. They are skipped unless
// TF_ACC is set.

// testAccPreCheckIRC is testAccPreCheck plus the IRC address, again only local.
func testAccPreCheckIRC(t *testing.T) {
	t.Helper()
	testAccPreCheck(t)
	address := os.Getenv(envIRCAddress)
	if address == "" {
		t.Fatalf("%s must be set (run `make testacc`)", envIRCAddress)
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatalf("%s is not host:port: %v", envIRCAddress, err)
	}
	switch host {
	case "localhost", "127.0.0.1", "::1":
	default:
		t.Fatalf("acceptance tests only run against a local server, not %q", host)
	}
}

func testAccIRCConfig() *ircConfig {
	return &ircConfig{address: os.Getenv(envIRCAddress), insecureSkipVerify: true}
}

func testAccChannelConfig(founder, bot, channel, extra string) string {
	return fmt.Sprintf(`provider "ergo" {
  irc_insecure_skip_verify = true
}

resource "ergo_account" "founder" {
  name     = %q
  password = %q
}

resource "ergo_account" "bot" {
  name     = %q
  password = %q
}

resource "ergo_channel" "test" {
  name             = %q
  founder          = ergo_account.founder.name
  founder_password = ergo_account.founder.password
  depends_on       = [ergo_account.bot]
%s}
`, founder, testAccPassword, bot, testAccPassword2, channel, extra)
}

// testAccChannelModes is the modes and account_modes lines of a configuration.
func testAccChannelModes(modes, bot, mode string) string {
	return fmt.Sprintf("  modes            = %q\n  account_modes    = { %q = %q }\n", modes, bot, mode)
}

// testAccChannelOnlyConfig is a channel whose founder account is not managed
// by the configuration.
func testAccChannelOnlyConfig(founder, channel string) string {
	return fmt.Sprintf(`provider "ergo" {
  irc_insecure_skip_verify = true
}

resource "ergo_channel" "test" {
  name             = %q
  founder          = %q
  founder_password = %q
}
`, channel, founder, testAccPassword)
}

// testAccCheckChannelOnServer passes when the server has the channel with the
// modes and the account modes, read over IRC as the founder, independently of
// what the state says.
func testAccCheckChannelOnServer(founder, channel, modes string, accountModes map[string]string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		ctx := context.Background()
		s, err := dialIRC(ctx, testAccIRCConfig(), founder, testAccPassword)
		if err != nil {
			return err
		}
		defer s.close()
		if err := s.join(ctx, channel); err != nil {
			return err
		}
		flags, err := s.channelModes(ctx, channel)
		if err != nil {
			return err
		}
		if got := canonicalModes(channelFlagSet(flags)); got != modes {
			return fmt.Errorf("modes of %s on the server are %s, want %s", channel, got, modes)
		}
		have, err := s.accountModes(ctx, channel)
		if err != nil {
			return err
		}
		got := stateAccountModes(have, founder, nil)
		if len(got) != len(accountModes) {
			return fmt.Errorf("account modes of %s on the server are %v, want %v", channel, got, accountModes)
		}
		for account, mode := range accountModes {
			if got[account] != mode {
				return fmt.Errorf("account modes of %s on the server are %v, want %v", channel, got, accountModes)
			}
		}
		return nil
	}
}

// testAccCheckChannelUnregistered passes when no channel of the state is
// registered any more: destroy runs CS UNREGISTER.
func testAccCheckChannelUnregistered(s *terraform.State) error {
	c, err := testAccClient()
	if err != nil {
		return err
	}
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "ergo_channel" {
			continue
		}
		info, _, err := c.channel(context.Background(), rs.Primary.ID)
		if err != nil {
			return err
		}
		if info.Registered {
			return fmt.Errorf("channel %s is still registered after destroy", rs.Primary.ID)
		}
	}
	return nil
}

func TestAccChannelLifecycle(t *testing.T) {
	founder, bot := testAccName(), testAccName()
	channel := "#" + testAccName()
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckIRC(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckChannelUnregistered,
		Steps: []resource.TestStep{
			{
				// Create. The step also proves that a second plan is empty (the
				// test library plans again after apply and fails otherwise):
				// the refresh reads the modes and the account modes back over IRC
				// and they equal the configuration.
				Config: testAccChannelConfig(founder, bot, channel, testAccChannelModes("+nt", bot, "v")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("ergo_channel.test", "id", channel),
					resource.TestCheckResourceAttr("ergo_channel.test", "founder", founder),
					resource.TestCheckResourceAttr("ergo_channel.test", "modes", "+nt"),
					resource.TestCheckResourceAttr("ergo_channel.test", "account_modes.%", "1"),
					resource.TestCheckResourceAttr("ergo_channel.test", "account_modes."+bot, "v"),
					resource.TestCheckResourceAttrSet("ergo_channel.test", "registered_at"),
					testAccCheckChannelOnServer(founder, channel, "+nt", map[string]string{bot: "v"}),
				),
			},
			{
				// Import by channel name. Modes and the password cannot be read
				// without the password, which an import does not have.
				ResourceName:            "ergo_channel.test",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"founder_password", "modes", "account_modes"},
			},
			{
				// Change both in place.
				Config: testAccChannelConfig(founder, bot, channel, testAccChannelModes("+mnt", bot, "o")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("ergo_channel.test", "modes", "+mnt"),
					resource.TestCheckResourceAttr("ergo_channel.test", "account_modes."+bot, "o"),
					testAccCheckChannelOnServer(founder, channel, "+mnt", map[string]string{bot: "o"}),
				),
			},
			{
				// Not managing the modes any more leaves them as they are.
				Config: testAccChannelConfig(founder, bot, channel, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("ergo_channel.test", "modes"),
					testAccCheckChannelOnServer(founder, channel, "+mnt", map[string]string{bot: "o"}),
				),
			},
		},
	})
}

func TestAccChannelAlreadyRegisteredPointsToImport(t *testing.T) {
	founder := testAccName()
	channel := "#" + testAccName()
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheckIRC(t)
			ctx := context.Background()
			c, err := testAccClient()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.register(ctx, founder, testAccPassword); err != nil {
				t.Fatalf("registering %s: %v", founder, err)
			}
			s, err := dialIRC(ctx, testAccIRCConfig(), founder, testAccPassword)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			if err := s.join(ctx, channel); err != nil {
				t.Fatal(err)
			}
			if err := s.registerChannel(ctx, channel); err != nil {
				t.Fatalf("registering %s: %v", channel, err)
			}
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      testAccChannelOnlyConfig(founder, channel),
				ExpectError: regexp.MustCompile(`Ergo channel already registered`),
			},
		},
	})
}
