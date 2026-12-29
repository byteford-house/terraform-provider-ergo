# The import id is the channel name. Put founder and founder_password in the
# configuration first: the state has neither after the import, and the next
# apply sets them (and the modes) as configured.
terraform import ergo_channel.iot '#iot'
