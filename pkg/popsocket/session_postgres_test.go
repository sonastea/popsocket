package popsocket

import "testing"

func TestSessionStorePostgres(t *testing.T) {
	pool, _ := newSavePostgres(t)
	ctx := t.Context()
	// The Discord row IDs belong to the other user on purpose.
	_, err := pool.Exec(ctx, `
		CREATE TABLE "DiscordUser" (id integer PRIMARY KEY, "discordId" text NOT NULL UNIQUE, "userId" integer UNIQUE);
		INSERT INTO "DiscordUser" VALUES (1, 'discord-of-2', 2), (2, 'unregistered', NULL);
	`)
	if err != nil {
		t.Fatal(err)
	}
	store := NewSessionStore(pool)

	if id, err := store.UserFromDiscordID(ctx, "discord-of-2"); err != nil || id != 2 {
		t.Errorf("UserFromDiscordID() = %d, %v, want user 2", id, err)
	}
	if id, err := store.UserFromDiscordID(ctx, "unregistered"); err == nil {
		t.Errorf("UserFromDiscordID() = %d for a Discord user without an account", id)
	}
}
