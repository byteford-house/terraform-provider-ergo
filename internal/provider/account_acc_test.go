package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Acceptance tests need a throwaway Ergo server with the HTTP API enabled.
// `make testacc` starts one in Docker (testdata/ircd.yaml) and sets
// ERGO_ENDPOINT and ERGO_API_TOKEN; they are skipped unless TF_ACC is set.

const (
	testAccPassword  = "acc-test-passphrase-one"
	testAccPassword2 = "acc-test-passphrase-two"
)

var testAccProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"ergo": providerserver.NewProtocol6WithError(New("test")()),
}

// testAccPreCheck refuses to run against anything but a local server, so a
// stray environment can never point the tests at a real one.
func testAccPreCheck(t *testing.T) {
	t.Helper()
	for _, name := range []string{envEndpoint, envAPIToken} {
		if os.Getenv(name) == "" {
			t.Fatalf("%s must be set (run `make testacc`)", name)
		}
	}
	u, err := url.Parse(os.Getenv(envEndpoint))
	if err != nil {
		t.Fatalf("%s is not a URL: %v", envEndpoint, err)
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
	default:
		t.Fatalf("acceptance tests only run against a local server, not %q", u.Hostname())
	}
}

// testAccClient talks to the server of the environment, as the provider does.
func testAccClient() (*apiClient, error) {
	base, err := apiURL(os.Getenv(envEndpoint))
	if err != nil {
		return nil, err
	}
	return newAPIClient(&http.Client{Timeout: requestTimeout}, base, os.Getenv(envAPIToken)), nil
}

func testAccName() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "tfacc" + hex.EncodeToString(b)
}

func testAccConfig(name, password, extra string) string {
	return fmt.Sprintf(`provider "ergo" {}

resource "ergo_account" "test" {
  name     = %q
  password = %q
%s}
`, name, password, extra)
}

// testAccCheckServer passes when the server has the account with the settings.
func testAccCheckServer(name string, want accountSettings) resource.TestCheckFunc {
	return func(*terraform.State) error {
		c, err := testAccClient()
		if err != nil {
			return err
		}
		got, err := c.getSettings(context.Background(), name)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("settings of %s on the server are %+v, want %+v", name, got, want)
		}
		return nil
	}
}

// testAccCheckPassword passes when the server accepts the password of the account.
func testAccCheckPassword(name, password string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		c, err := testAccClient()
		if err != nil {
			return err
		}
		_, err = c.post(context.Background(), "/v1/check_auth", passphraseBody{AccountName: name, Passphrase: password}, password)
		if err != nil {
			return fmt.Errorf("the server does not accept the password of %s: %w", name, err)
		}
		return nil
	}
}

// testAccCheckStillOnServer passes when every ergo_account of the state is
// still registered: destroying the resource does not delete the account.
func testAccCheckStillOnServer(s *terraform.State) error {
	c, err := testAccClient()
	if err != nil {
		return err
	}
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "ergo_account" {
			continue
		}
		if _, err := c.details(context.Background(), rs.Primary.ID); err != nil {
			return fmt.Errorf("account %s should still be on the server after destroy: %w", rs.Primary.ID, err)
		}
	}
	return nil
}

func TestAccAccountLifecycle(t *testing.T) {
	name, renamed := testAccName(), testAccName()
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckStillOnServer,
		Steps: []resource.TestStep{
			{
				// Create with defaults only. The step also proves that a second
				// plan is empty (the test library plans again after apply).
				Config: testAccConfig(name, testAccPassword, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("ergo_account.test", "id", name),
					resource.TestCheckResourceAttr("ergo_account.test", "always_on", "default"),
					resource.TestCheckResourceAttr("ergo_account.test", "auto_away", "default"),
					resource.TestCheckResourceAttr("ergo_account.test", "replay_joins", "commands-only"),
					resource.TestCheckResourceAttr("ergo_account.test", "email", ""),
					resource.TestCheckResourceAttrSet("ergo_account.test", "registered_at"),
					testAccCheckPassword(name, testAccPassword),
					testAccCheckServer(name, accountSettings{AlwaysOn: "default", AutoAway: "default", ReplayJoins: "commands-only"}),
				),
			},
			{
				// Import by account name. The password cannot be read back.
				ResourceName:            "ergo_account.test",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"password"},
			},
			{
				// Change the password and every setting in place.
				Config: testAccConfig(name, testAccPassword2, `  always_on    = "on"
  auto_away    = "off"
  replay_joins = "on"
  email        = "tfacc@example.com"
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("ergo_account.test", "always_on", "on"),
					resource.TestCheckResourceAttr("ergo_account.test", "auto_away", "off"),
					resource.TestCheckResourceAttr("ergo_account.test", "replay_joins", "on"),
					resource.TestCheckResourceAttr("ergo_account.test", "email", "tfacc@example.com"),
					testAccCheckPassword(name, testAccPassword2),
					testAccCheckServer(name, accountSettings{AlwaysOn: "on", AutoAway: "off", ReplayJoins: "on", Email: "tfacc@example.com"}),
				),
			},
			{
				// Another name is another account: the old one stays on the server.
				Config: testAccConfig(renamed, testAccPassword, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("ergo_account.test", "id", renamed),
					testAccCheckPassword(renamed, testAccPassword),
					testAccCheckPassword(name, testAccPassword2),
				),
			},
		},
	})
}

func TestAccAccountExistsPointsToImport(t *testing.T) {
	name := testAccName()
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			c, err := testAccClient()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.register(context.Background(), name, testAccPassword2); err != nil {
				t.Fatalf("registering %s: %v", name, err)
			}
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      testAccConfig(name, testAccPassword, ""),
				ExpectError: regexp.MustCompile(`Ergo account already exists`),
			},
		},
	})
}
