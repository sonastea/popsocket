# Several instances

One instance of popsocket is enough for a long time. Use a larger server first: that
doesn't need any changes, and the connection pool grows with the number of CPUs unless
`pool_max_conns` in `DATABASE_URL` sets it. Several instances are for when that isn't
enough, or to not disconnect everyone at once when one stops.

Every instance needs `MULTI_INSTANCE=true`. Without it each of them thinks that it's the
only one, and people on different instances don't get messages from each other until
their inbox loads again.

## With Docker

`docker-compose.multi.yml` starts two instances behind HAProxy, or as many as
`POPSOCKET_INSTANCES` says (up to 10, see `haproxy.cfg`):

    docker compose -f docker-compose.yml -f docker-compose.multi.yml up -d --build

Then send everything to `popsocket-lb:8081` instead of `popsocket:8081`.

On the kpoppop server, use `docker-compose.multi.prod.yml` instead of
`docker-compose.prod.yml`, and change the address in the settings of cloudflared:

    docker compose -f docker-compose.yml -f docker-compose.multi.yml -f docker-compose.multi.prod.yml up -d --build

Any other load balancer works too. It has to forward websockets with their `Origin` and
`Cookie`, keep quiet connections open for more than a minute, and check `/healthz`. It
doesn't matter which instance somebody is sent to, also when they connect again.

Stop the instance without `MULTI_INSTANCE` before starting those that have it. When
going back to one, remove the `convos:*` keys in Valkey or wait 15 minutes: those inboxes
can be from before.

Docker restarts all instances at once. To keep one running, restart them one by one.

## How it works

PostgreSQL has every message, and is what counts. Valkey only makes it fast.

- **Pub/sub** (`instances.go`): what an instance delivers is also published on a channel
  in Valkey, and the others deliver it to their own connections right away. Nothing waits
  for that.
- **Catching up** (`catchup.go`): every second, each instance looks in PostgreSQL for
  messages that it didn't deliver yet. It always does, because it can't tell that another
  instance failed to publish.
- **Refreshing** (`refresh.go`): what was read and seen can't be found that way. Everyone
  on an instance gets their inbox again after it lost the connection to Valkey, and so
  does anyone who was in an event that couldn't be published. It's one user at a time,
  about 45 per second. kpoppop keeps the open conversation.

Inboxes aren't cached. An instance that can't reach Valkey couldn't clear the cache, and
the others would show old ones.

### When is every message handled?

Ids don't say that: a message can get its id first and be saved last. Each instance
remembers the ids it handled, and only forgets those that nothing can come before
anymore. It knows that from the transactions in `pg_locks`: once every transaction that
was saving something when an id was given out is done, all messages up to that id can be
seen. Starting waits for the same thing, before anyone can connect.

That needs ids from a sequence without a cache, which is what Prisma creates. A
transaction that writes to `Message` and stays open makes each instance remember more
ids, and is logged as `a message is being saved for too long` after a minute.

### Order

Inboxes are sorted by `createdAt`, which is from the clock of PostgreSQL. kpoppop adds
what comes in at the end, so when a message belongs before one that was already delivered,
both users get their inbox again. The same happens when a message and that it was read
overtake each other. It can be in the wrong place for a moment until then, mostly while
Valkey is down. Rarely, a tab that was opened while the earlier message was being saved
keeps it there until its inbox loads again. Sorting in kpoppop would solve both.

## When something is down

| | What happens |
| --- | --- |
| Valkey | Messages between instances take up to a second. Typing isn't shown, and seen comes when it's back |
| Valkey, for one instance | The same, for what goes to and from that instance |
| An instance | Its users connect to another one and get their inbox. What they were sending right then is shown as failed, if it wasn't saved |
| PostgreSQL | Nothing can be sent or loaded, like with one instance |
| PostgreSQL, for one instance | Nobody new is sent to it. Who is already connected can't send, and gets what they missed when it's back |

Valkey isn't part of `/healthz`, everything works without it. The logs have
`publishing to other instances failed`, and `recovered` with how long it took. Every
line has the instance in `service.instance.id`.

An instance that missed 500 messages or more, because it couldn't reach PostgreSQL, sends
inboxes instead of each message. That's the same as connecting again: kpoppop gets older
ones when somebody scrolls up.

What is still wrong until the inbox loads again: when an instance marks something as read,
can't reach Valkey, and stops before it can, others don't hear that it was read.

## Limits

Those in `limits.go` are per instance, so two of them allow twice as much. So is the
connection pool, and all of them together have to fit in `max_connections` of PostgreSQL.
