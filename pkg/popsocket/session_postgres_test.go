package popsocket

import (
	"slices"
	"testing"
)

func TestSessionStorePostgres(t *testing.T) {
	pool, _ := newSavePostgres(t)
	ctx := t.Context()
	// The Discord row IDs belong to the other user on purpose.
	_, err := pool.Exec(ctx, `
		CREATE TYPE "UserStatus" AS ENUM ('ACTIVE', 'BANNED', 'SUSPENDED');
		ALTER TABLE "User" ADD status "UserStatus" NOT NULL DEFAULT 'ACTIVE';
		CREATE TABLE "Session" (sid text NOT NULL UNIQUE, data text NOT NULL, "expiresAt" timestamptz NOT NULL);
		CREATE TABLE "DiscordUser" (id integer PRIMARY KEY, "discordId" text NOT NULL UNIQUE, "userId" integer UNIQUE);
		INSERT INTO "User" (id, username, status) VALUES (3, 'banned', 'BANNED');
		INSERT INTO "Session" VALUES ('live', '{}', now() + interval '1 day'), ('expired', '{}', now() - interval '1 day');
		INSERT INTO "DiscordUser" VALUES (1, 'discord-of-2', 2), (2, 'unregistered', NULL);
	`)
	if err != nil {
		t.Fatal(err)
	}
	store := NewSessionStore(pool)

	for _, tt := range []struct {
		name   string
		sid    string
		userID int32
		want   bool
	}{
		{"live session", "live", 1, true},
		{"expired session", "expired", 1, false},
		{"missing session", "missing", 1, false},
		{"banned user", "live", 3, false},
		{"missing user", "live", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := store.IsValid(ctx, tt.sid, tt.userID)
			if err != nil || got != tt.want {
				t.Errorf("IsValid() = %v, %v, want %v", got, err, tt.want)
			}
		})
	}

	invalid, err := store.invalidSessions(ctx, []sessionRef{
		{"live", 1}, {"expired", 1}, {"missing", 1}, {"live", 3}, {"live", 0}, {"live", 2},
	})
	slices.Sort(invalid)
	if want := []int{1, 2, 3, 4}; err != nil || !slices.Equal(invalid, want) {
		t.Errorf("invalidSessions() = %v, %v, want %v", invalid, err, want)
	}

	if id, err := store.UserFromDiscordID(ctx, "discord-of-2"); err != nil || id != 2 {
		t.Errorf("UserFromDiscordID() = %d, %v, want user 2", id, err)
	}
	if id, err := store.UserFromDiscordID(ctx, "unregistered"); !isMissingSession(err) {
		t.Errorf("UserFromDiscordID() = %d, %v for a Discord user without an account", id, err)
	}
}
