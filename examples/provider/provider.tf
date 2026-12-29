provider "ergo" {
  endpoint  = "https://irc.example.com" # or ERGO_ENDPOINT
  api_token = var.ergo_api_token        # or ERGO_API_TOKEN (sensitive)

  # Only for ergo_channel, which registers the channel over IRC (TLS).
  irc_address = "irc.example.com:6697" # or ERGO_IRC_ADDRESS
}
