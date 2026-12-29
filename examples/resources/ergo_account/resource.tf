resource "ergo_account" "hermes" {
  name     = "hermes"
  password = var.hermes_password # sensitive; kept in the Terraform state

  # All optional.
  always_on    = "on"
  auto_away    = "off"
  replay_joins = "on"
  email        = "hermes@example.com"
}
