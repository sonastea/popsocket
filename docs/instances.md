# Several instances

Any number of instances of popsocket work together, without a setting. They don't know
about each other or how many there are: those with the same PostgreSQL and the same
Valkey are a group. Instances can start and stop at any time.

They all need the same:

- `DATABASE_URL`, the database of kpoppop. popsocket doesn't add anything to its schema,
  so the migrations of kpoppop go first: `Message` has to have `clientId`
- `REDIS_URL`
- `SESSION_SECRET_KEY`

And something that sends people to any of them. It has to forward websockets with their
`Origin` and `Cookie`, keep quiet connections open for more than a minute, and check
`/healthz`. It doesn't matter which instance somebody is sent to, also when they connect
again.

One instance is enough for a long time. A larger server doesn't need any changes, and the
connection pool grows with the number of CPUs unless `pool_max_conns` in `DATABASE_URL`
sets it. Several instances are for when that isn't enough, or to not disconnect everyone
at once when one stops.

## Example with Docker

`examples/docker-compose.multi.yml` starts two instances behind HAProxy, or as many as
`POPSOCKET_INSTANCES` says (up to 10, see `examples/haproxy.cfg`). Everything then has to
go to `popsocket-lb:8081` instead of `popsocket:8081`.

    docker compose -f docker-compose.yml -f examples/docker-compose.multi.yml up -d --build

On the kpoppop server, use `examples/docker-compose.multi.prod.yml` too, instead of
`docker-compose.prod.yml`, and change the address in the settings of cloudflared.

Docker restarts all instances at once. To keep one running, restart them one by one.

Docker isn't needed. These are only examples: any load balancer works, and so do instances
on different servers.

## Coming from a version before this

Those cached inboxes in Valkey, and don't tell others about messages. Stop it before
starting this one, which `docker compose up` does by itself. When going back to it, remove
the `convos:*` keys in Valkey: inboxes in there can be from before.

## How it works

PostgreSQL has every message, and is what counts. Valkey only makes it fast.

- **Pub/sub** (`instances.go`): what an instance delivers is also published on a channel
  in Valkey, and the others deliver it to their own connections right away. Nothing waits
  for that, and nothing is stored in Valkey.
- **Catching up** (`catchup.go`): every second, each instance looks in PostgreSQL for
  messages that it didn't deliver yet. It always does, because it can't tell that another
  instance failed to publish.
- **Refreshing** (`refresh.go`): what was read and seen can't be found that way. Everyone
  on an instance gets their inbox again after it lost the connection to Valkey, and so
  does anyone who was in an event that couldn't be published. It's one user at a time,
  about 45 per second. kpoppop keeps the open conversation.

Inboxes always come from PostgreSQL. With a cache, an instance that can't reach Valkey
couldn't clear it, and the others would show old ones.

### Who is in the group?

The name of the channel has the id of the PostgreSQL cluster, the database and the schema.
Staging and production can use the same Valkey, as long as their databases were created
separately. An exact copy of the files of a database has the same id: never use one with
the same Valkey.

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

### Sending again

Whoever sends a message and doesn't hear that it was saved can send it again with the
same `client_id`, to any instance. It's only saved once, also when the first one is still
being saved: there can't be two with the same `userId` and `clientId`. Only the
connection that sent it again gets an answer, which is the message as it was saved.

## When something is down

| | What happens |
| --- | --- |
| Valkey | Messages between instances take up to a second. Typing isn't shown, and seen comes when it's back |
| Valkey, for one instance | The same, for what goes to and from that instance |
| An instance | Its users connect to another one and get their inbox. What they were sending right then is shown as failed, if it wasn't saved |
| PostgreSQL | Nothing can be sent or loaded, like with one instance |
| PostgreSQL, for one instance | Nobody new is sent to it. Who is already connected can't send, and gets what they missed when it's back |

`messages aren't published by another instance` is logged when that's what it looks like
three times in a minute, and nothing was wrong here in the minute before. Another instance
then can't reach Valkey, or has another `REDIS_URL`. Messages still arrive, up to a second
later, but what was read can be wrong until the inbox loads again. So with another
`REDIS_URL`, don't leave it like that.

Valkey isn't part of `/healthz`, messages also arrive without it. The logs have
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
