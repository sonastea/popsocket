package popsocket

import (
	"fmt"
	"testing"
)

// BenchmarkConvosPostgres is getting an inbox that isn't cached, which is what
// happens after every message to or from the user. Types and indexes are those
// of kpoppop.
func BenchmarkConvosPostgres(b *testing.B) {
	for _, size := range []struct{ convos, messages int }{{10, 10}, {20, 50}, {50, 200}} {
		b.Run(fmt.Sprintf("convos=%d/messages=%d", size.convos, size.convos*size.messages), func(b *testing.B) {
			pool, _ := newSavePostgres(b)
			for _, query := range []string{
				`ALTER TABLE "User" ADD status text NOT NULL DEFAULT 'ACTIVE'`,
				`ALTER TABLE "Message" DROP CONSTRAINT "Message_convId_fkey"`,
				`ALTER TABLE "Conversation" ALTER convid TYPE uuid USING convid::uuid`,
				`ALTER TABLE "Message" ALTER "convId" TYPE uuid USING "convId"::uuid`,
				`CREATE INDEX ON "_ConversationToUser" ("B")`,
				`CREATE INDEX ON "Message" ("convId", "createdAt")`,
				`CREATE INDEX ON "Message" ("recipientId", read)`,
				`INSERT INTO "User" SELECT i, 'user' || i, 'User ' || i, 'photo.png' FROM generate_series(3, 200) i`,
				fmt.Sprintf(`INSERT INTO "Conversation" (convid) SELECT gen_random_uuid() FROM generate_series(1, %d)`, size.convos),
				`INSERT INTO "_ConversationToUser" SELECT id, unnest(ARRAY[1, id + 2]) FROM "Conversation"`,
				fmt.Sprintf(`INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read)
					SELECT c.convid, CASE i %% 2 WHEN 0 THEN 1 ELSE c.id + 2 END, CASE i %% 2 WHEN 0 THEN c.id + 2 ELSE 1 END,
						repeat('lorem ipsum ', 1 + i %% 8), '2026-01-01'::timestamptz + i * interval '1 minute', false, i < %d
					FROM "Conversation" c, generate_series(1, %d) i ORDER BY i, c.id`, size.messages-2, size.messages),
				// Conversations of others, or reading the whole table would be the fastest.
				`WITH created AS (INSERT INTO "Conversation" (convid) SELECT gen_random_uuid() FROM generate_series(1, 4000) RETURNING id, convid),
					members AS (INSERT INTO "_ConversationToUser" SELECT id, unnest(ARRAY[60 + id % 70, 130 + id % 70]) FROM created)
					INSERT INTO "Message" ("convId", "recipientId", "userId", content, "createdAt", "fromSelf", read)
					SELECT convid, 60 + id % 70, 130 + id % 70, repeat('lorem ipsum ', 1 + i % 8),
						'2026-01-01'::timestamptz + i * interval '1 minute', false, true
					FROM created, generate_series(1, 50) i ORDER BY i, id`,
				`VACUUM ANALYZE "Message"`,
				`ANALYZE`,
			} {
				if _, err := pool.Exec(b.Context(), query); err != nil {
					b.Fatal(err)
				}
			}
			for _, limited := range []bool{false, true} {
				b.Run(fmt.Sprintf("limited=%t", limited), func(b *testing.B) {
					store := NewMessageStore(nil, pool, WithLimitedInbox(limited))
					b.ReportAllocs()
					size := 0
					for b.Loop() {
						encoded, err := store.queryConvos(b.Context(), 1)
						if err != nil {
							b.Fatal(err)
						}
						size = len(wrapConvos(encoded))
					}
					b.ReportMetric(float64(size), "inbox-bytes")
				})
			}
		})
	}
}
