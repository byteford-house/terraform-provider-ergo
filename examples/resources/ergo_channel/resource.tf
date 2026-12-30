# The founder is an account that exists already (here an ergo_account). The
# resource logs in as it over IRC, with the password, to register the channel.
resource "ergo_channel" "iot" {
  name             = "#iot"
  founder          = ergo_account.bot_hermes.name
  founder_password = ergo_account.bot_hermes.password # sensitive; kept in the Terraform state

  # Both optional. Not set means: left as the server has it.
  modes = "+nt" # persistent channel modes, letters in ascending order

  # Persistent per-account modes (CS AMODE): a admin, o operator, h halfop, v voice.
  account_modes = {
    bot-hermes = "o"
    cores3     = "v"
  }
}
