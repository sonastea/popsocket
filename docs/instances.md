# Run one instance

Run only one instance of popsocket at a time. With more, everything is still saved,
but people on different instances don't get messages, typing and seen from each other
until their inbox loads again.

`PopSocket.clients` only has the connections of its own process, and these are the
places that send to it:

- `processRegularMessage`: messages, to the recipient and the other tabs of the sender
- `read`: read and seen
- `typing`: typing, which isn't even checked when the recipient isn't on the instance

## When one isn't enough

Use a larger server first. That doesn't need any changes, and the connection pool
grows with the number of CPUs unless `pool_max_conns` in `DATABASE_URL` sets it.

More instances are for when that isn't enough, or to deploy without disconnecting
everyone. Nothing below is built yet.

## What more instances need

### Pub/sub, to deliver right away

Each instance publishes what it delivers on a Valkey channel, and delivers what the
others publish.

- Deliver to its own connections first, without waiting for Valkey. Publish with an id
  of the instance, to ignore its own.
- Count what comes from another instance in `deliveries` before sending it, like its
  own. An inbox that was read before it is then read again. `saving` can stay per
  instance: it prevents duplicates, which kpoppop already ignores by message id.
- Never wait for Valkey to publish while holding `mu`, and keep the order of messages.

### A catch-up check, for what pub/sub misses

Valkey doesn't keep what is published for an instance that isn't subscribed at that
moment. An instance also can't tell that another one failed to publish. So each one
asks PostgreSQL for recent messages every 5 seconds, always, and handles those that it
didn't have yet:

- Deliver them to its own connections. Remember the ids of recent messages, including
  those it saved or got from pub/sub, to deliver each one once.
- Clear the cached inbox of both users before that, connected or not. The instance that
  saved it may not have been able to, and the cache can otherwise be out of date for as
  long as `convosTTL`.
- Look back 30 seconds before the last check that worked, not only after the last id.
  Messages can be committed in another order than their ids, up to `saveTimeout` later.
- Go by `id`, there is no index on only `createdAt`.

kpoppop adds a message that comes in at the end of the conversation. It has to put it
in order instead, one from this check can be older than what is already there.

Seen and read aren't in this check, they are right again when the inbox loads. Typing
is only of use right now.

### When pub/sub is down

Messages between instances arrive up to about 5 seconds later. Log a warning, but don't
show anything to users, and don't make `/healthz` fail: every instance would be
unhealthy while all of them work. kpoppop already shows when a message isn't saved, and
when it can't connect.

### Limits

Those in `limits.go` are per instance, so two of them allow twice as much. So is the
connection pool, and all of them together have to fit in `max_connections` of
PostgreSQL.
