# terraform-provider-ergo

Terraform provider for the [Ergo](https://ergo.chat) IRC server, built on
[terraform-plugin-framework](https://github.com/hashicorp/terraform-plugin-framework).
It talks to Ergo's HTTP API (`/v1/...`), the same stack as
[terraform-provider-vikunja](https://github.com/byteford-house/terraform-provider-vikunja).

Status: early. Two resources, `ergo_account` and `ergo_channel` (docs in
`docs/resources/`, examples in `examples/`). There is no release yet and it is
not yet published to the Terraform Registry; see [Releases](#releases).

Forgejo (`software-dev/terraform-provider-ergo`) is the home of the code;
github.com/byteford-house/terraform-provider-ergo is a push mirror of it, which
the Terraform Registry reads. Open pull requests on Forgejo only.

## What the Ergo server needs

**Ergo v2.19.3 or later** (the `/v1/ns/*` routes). The HTTP API is off by
default; enable it in `ircd.yaml` with at least one bearer token:

```yaml
api:
    enabled: true
    listener: "127.0.0.1:8089"
    bearer-tokens:
        - "<a long random token>"   # `ergo gentoken`
```

The API is plain HTTP unless `api.tls` is set; put TLS in front of it (a
reverse proxy) when the provider runs on another host.

## Provider

```hcl
provider "ergo" {
  endpoint  = "https://irc.example.com" # or ERGO_ENDPOINT
  api_token = var.ergo_api_token        # or ERGO_API_TOKEN (sensitive)
}
```

- `endpoint`: base URL of the Ergo HTTP API; the routes are
  `<endpoint>/v1/...`. `http://` and `https://` are accepted (the tests use
  `http://127.0.0.1:...`; use `https://` in production). A redirect is
  reported as an error, not followed.
- `api_token`: one of `api.bearer-tokens`, sent as `Authorization: Bearer`.
  Sensitive. Whitespace around it is ignored.
- An attribute wins over its environment variable. Both are checked when the
  provider is configured; no request is made until a resource needs one.
- The token is never written to the state, to logs or to error messages. Every
  error text built from a server answer is scrubbed of the token and of the
  passphrase of the request first, so a server that echoes them back leaks
  nothing (unit test `TestSecretsReachNeitherLogsNorErrors`).
- `irc_address`: `host:port` of a TLS listener of the Ergo server (or
  `ERGO_IRC_ADDRESS`). Only `ergo_channel` needs it; without it `ergo_account`
  works as before and `ergo_channel` says what to set.
- `irc_insecure_skip_verify`: do not check the listener's certificate. For the
  acceptance tests (self-signed certificate) only.

## `ergo_account`

```hcl
resource "ergo_account" "hermes" {
  name     = "hermes"
  password = var.hermes_password

  always_on    = "on"  # default | on | off
  auto_away    = "off" # default | on | off
  replay_joins = "on"  # commands-only | on
  email        = "hermes@example.com"
}
```

| Argument        | What                                                                        |
| --------------- | --------------------------------------------------------------------------- |
| `name`          | Account name. Required. Changing it replaces the resource.                  |
| `password`      | Passphrase. Required, sensitive.                                            |
| `always_on`     | `default`, `on` or `off` (vocabulary of `/v1/ns/saget`). Default `default`. |
| `auto_away`     | `default`, `on` or `off`. Default `default`.                                |
| `replay_joins`  | `commands-only` or `on`. Default `commands-only`. See the note below.       |
| `email`         | Email address. Default empty (none).                                        |
| `registered_at` | Computed: when the account was registered.                                  |

Things to know (also on the resource's docs page):

- **The password cannot be read back.** It is kept in the state as planned
  (sensitive, but protect the state file). A password changed on the server is
  not detected.
- **Delete does not delete the account.** Ergo v2.19.3 has no unregister route
  in its HTTP API. Destroying the resource removes it from the state and prints
  a warning naming the account and the alternatives (`NS UNREGISTER` over IRC,
  or `/v1/ns/suspend/add` on a newer Ergo).
- **Creating an account that exists fails** with `ACCOUNT_EXISTS` and a hint to
  `terraform import ergo_account.<name> <account name>`. After an import the
  state has no password; the next apply sets the configured one with
  `/v1/ns/passwd`.
- **`replay_joins` has its own vocabulary.** `/v1/ns/saget` and `/v1/ns/saset`
  use `commands-only` and `on` for it (`irc/api.go` at v2.19.3: anything else
  is `INVALID_REQUEST`); only `always_on` and `auto_away` use
  `default`/`on`/`off`. The provider follows the server.
- `account_details` answers `success: false` with no error code for an account
  that does not exist, is unverified or is suspended; `ergo_account` treats all
  three as "gone" and plans to create it again.

## `ergo_channel`

```hcl
resource "ergo_channel" "iot" {
  name             = "#iot"
  founder          = ergo_account.bot_hermes.name
  founder_password = ergo_account.bot_hermes.password

  modes = "+nt"
  account_modes = {
    bot-hermes = "o"
    cores3     = "v"
  }
}
```

The HTTP API has no channel route, so the resource speaks IRC
(`github.com/ergochat/irc-go/ircevent`): TLS, SASL PLAIN as the founder,
`JOIN`, `CS REGISTER`, `MODE`, `CS AMODE`, `QUIT`; 10 seconds per command.
`internal/provider/irc.go` lists every numeric and notice it waits for with the
place in the Ergo source it comes from.

| Argument           | What                                                                                   |
| ------------------ | -------------------------------------------------------------------------------------- |
| `name`             | Channel name, starting with `#`. Required. Changing it replaces the resource.          |
| `founder`          | Account that registers and owns the channel. Required. Changing it replaces it.        |
| `founder_password` | Its password, used to log in only. Required, sensitive, kept in the state.             |
| `modes`            | Persistent channel modes, `+` and letters in ascending order (`+nt`). Optional.        |
| `account_modes`    | Map account to `a`, `o`, `h` or `v` (`CS AMODE`). Optional.                            |
| `registered_at`    | Computed: when the channel was registered.                                             |

Things to know (also on the resource's docs page):

- **Registration lasts** as long as Ergo's `ircd.db` does (it is on a CSI volume
  in the homelab). Who is in the channel, and operator or voice status given
  with `MODE`, is not kept; `account_modes` is.
- `modes` and `account_modes` are exact sets when set (a mode the server has and
  the configuration lacks is removed) and not managed when unset. A new channel
  starts with the server's `+ntC`, so `+nt` also removes `C`.
- **Delete** is `CS UNREGISTER`, which Ergo makes a two-step command: the
  provider sends the confirmation code the server names.
- **Creating a registered channel fails** with a hint to `terraform import
  ergo_channel.<name> '#channel'`. After an import put `founder` and
  `founder_password` in the configuration; the next apply logs in and sets the
  rest.
- ChanServ's answers are matched by their English text (`irc/chanserv.go` at
  v2.19.3).
- **A login the server drops** (`... failed: Disconnected by server.`) now ends
  with `The server said: ...`: the last few `ERROR`, `FAIL`, 4xx/5xx numeric and
  server `NOTICE` lines it sent before hanging up, with control characters
  removed and the founder's password redacted. Without such a line the message
  is unchanged.

## Releases

The provider's address is `registry.terraform.io/byteford-house/ergo` (set in
`main.go`). Releases are cut on GitHub from the push mirror, exactly as for the
Vikunja provider: pushing a semver tag runs `.github/workflows/release.yml`
(GoReleaser with `.goreleaser.yml`), which creates the GitHub release with the
assets the registry expects (`<name>_<version>_<os>_<arch>.zip`, `SHA256SUMS`,
its detached GPG signature, `manifest.json`). The workflow file is the Vikunja
provider's, unchanged. The steps that stay with Byteford are the same as in that
provider's README (public GitHub repository, repository secrets `GPG_PRIVATE_KEY`
and `PASSPHRASE`, publish on registry.terraform.io, push `v0.1.0`).

Every pull request runs a dry run (`release-dry-run` in
`.forgejo/workflows/test.yml`): `goreleaser check`, then `goreleaser release
--snapshot --clean --skip=sign` and a check of the 12 archives and the
checksum file.

## Development

Needs Go (the version in `go.mod`), `make`, and for the acceptance tests Docker
and a Terraform CLI.

| Command        | What it does                                                                                        |
| -------------- | --------------------------------------------------------------------------------------------------- |
| `make build`   | `go build ./...`                                                                                    |
| `make test`    | `go test ./...`: unit tests (an `httptest` stub of the routes); acceptance tests skip without `TF_ACC` |
| `make testacc` | acceptance tests against a throwaway `ghcr.io/ergochat/ergo:v2.19.3` container                      |
| `make docs`    | regenerate `docs/` with tfplugindocs from the schema, `templates/` and `examples/`                  |

### Tests

- Unit tests (`internal/provider/*_test.go`) call the resource's CRUD methods
  against `fakeErgo`, an `httptest` server with the answers of the five routes
  as Ergo v2.19.3 gives them (`irc/api.go`), including the quirks above. They
  cover: create then read is stable (so a second apply is an empty plan),
  `ACCOUNT_EXISTS` gives the import hint, a gone account leaves the state,
  update calls `passwd` and `saset` only when needed, delete only warns, import,
  provider configuration, and that neither the token nor a passphrase reaches a
  log line or an error text, even when the server echoes them.
- Acceptance tests (`account_acc_test.go`, `TF_ACC=1`): create, import,
  in-place update, rename, `ACCOUNT_EXISTS`, and that destroy leaves the
  account on the server. `make testacc` (`scripts/testacc.sh`) starts the
  container with `testdata/ircd.yaml` (the upstream `default.yaml` of v2.19.3
  with the API enabled; the header of the file lists the three edits), puts a
  random bearer token into a temporary copy, publishes the API on 127.0.0.1
  only and removes the container on every exit path. The acceptance tests
  refuse to run against any host but localhost.

Test values (the unit-test token and passphrases) are fixtures in `*_test.go`;
`testdata/ircd.yaml` holds only the placeholder `@API_TOKEN@`.

`ergo_channel` is tested the same way, with `fakeIRC` (`fake_irc_test.go`) next
to `fakeErgo`: an in-process TLS IRC server that answers SASL, `JOIN`, `MODE`
and the ChanServ commands with the texts of `irc/chanserv.go`, and records what
the client sent. The tests assert that the first apply sends one `CS REGISTER`
and the `MODE` and `CS AMODE` lines, that the second apply sends nothing but the
login, `JOIN`, the two reads and `QUIT`, and that the founder's password is in
no log line or error text. The acceptance tests (`channel_acc_test.go`) use the
same container with its TLS port (6697) published on 127.0.0.1 and
`ERGO_IRC_ADDRESS` set by `make testacc`.

## CI

`.forgejo/workflows/test.yml` (Forgejo Actions, runner label `self-hosted`, no
Node.js: plain git checkout, Go/Terraform/GoReleaser downloaded with a pinned
SHA-256) runs on pull requests and on `main`: build, vet, gofmt and unit tests;
`make testacc` when the runner has a Docker daemon (the log says so loudly when
it has none, and the acceptance tests are then not run); and, on pull requests,
the release dry run.
