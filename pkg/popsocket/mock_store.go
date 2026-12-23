package popsocket

import "context"

type MockSessionStore struct {
	FindFunc              func(ctx context.Context, sid string) (Session, error)
	IsValidFunc           func(ctx context.Context, sid string, userID int32) (bool, error)
	UserFromDiscordIDFunc func(ctx context.Context, discordID string) (int32, error)
}

func (m *MockSessionStore) Find(ctx context.Context, sid string) (Session, error) {
	return m.FindFunc(ctx, sid)
}

func (m *MockSessionStore) IsValid(ctx context.Context, sid string, userID int32) (bool, error) {
	return m.IsValidFunc(ctx, sid, userID)
}

func (m *MockSessionStore) UserFromDiscordID(ctx context.Context, discordID string) (int32, error) {
	return m.UserFromDiscordIDFunc(ctx, discordID)
}
