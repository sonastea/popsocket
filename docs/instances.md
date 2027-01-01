# Run one instance

Run only one instance of popsocket at a time. With more, everything is still saved,
but people on different instances don't get messages, typing and seen from each other
until their inbox loads again.

`PopSocket.clients` only has the connections of its own process, and these are the
places that send to it:

- `processRegularMessage`: messages, to the recipient and the other tabs of the sender
- `read`: read and seen
- `typing`: typing, which isn't even checked when the recipient isn't on the instance

The limits in `limits.go` are also per instance, and so is the size of the connection
pool (`pool_max_conns` in `DATABASE_URL`).

## What more instances need

Each instance publishes what it delivers on a Valkey channel, and delivers what the
others publish.

- Deliver to its own connections first, without Valkey. Publish with an id of the
  instance, to ignore its own. One instance then works the same as now, also when
  Valkey isn't available.
- Count what comes from another instance in `deliveries` before sending it, like its
  own. An inbox that was read before it is then read again. `saving` can stay per
  instance: it prevents duplicates, which kpoppop already ignores by message id.
- Valkey doesn't keep what is published for an instance that isn't subscribed at that
  moment. `Receive` of valkey-go subscribes again by itself, so use
  `WithOnSubscriptionHook` to notice, and send everyone on the instance their inbox
  again, spread out over a few seconds.
- Never wait for Valkey to publish while holding `mu`, and keep the order of messages.
