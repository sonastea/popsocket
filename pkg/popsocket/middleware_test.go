package popsocket

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sonastea/popsocket/pkg/testutil"
)

func TestNewSessionMiddleware(t *testing.T) {
	sm := NewSessionMiddleware(&MockSessionStore{})

	if _, ok := interface{}(sm).(SessionMiddleware); !ok {
		t.Fatalf("Expected variable to be of type SessionMiddleware")
	}
}

func TestValidateCookie(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")

	secretKey, err := testutil.SetRandomTestSecretKey()
	if err != nil {
		t.Fatalf("Unable to set random test secret key: %s", err)
	}

	expectedSID := "s9foo"
	expectedDiscordID := "9"
	expectedUserID := int32(9)
	cookie, err := testutil.CreateSignedCookie(expectedSID, secretKey)
	if err != nil {
		t.Fatalf("Unable to create signed cookie: %s", err)
	}

	t.Run("Valid Cookie and Session With UserID", func(t *testing.T) {
		mockStore := &MockSessionStore{
			IsValidFunc: func(context.Context, string, int32) (bool, error) { return true, nil },
			FindFunc: func(ctx context.Context, sid string) (Session, error) {
				return Session{
					SID: expectedSID,
					Data: SessionData{
						Passport: Passport{
							User: User{
								ID:        expectedUserID,
								DiscordID: &expectedDiscordID,
							},
						},
					},
				}, nil
			},
		}
		sm := NewSessionMiddleware(mockStore)

		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: "connect.sid", Value: cookie})
		rr := httptest.NewRecorder()

		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userID := r.Context().Value(USER_ID_KEY)
			if userID != expectedUserID {
				t.Fatalf("Expected UserID %v, got %v", expectedUserID, userID)
			}
		})

		handler := sm.ValidateCookie(nextHandler)
		handler.ServeHTTP(rr, req)
	})

	t.Run("Valid Cookie and Session With DiscordID", func(t *testing.T) {
		mockStore := &MockSessionStore{
			IsValidFunc: func(context.Context, string, int32) (bool, error) { return true, nil },
			FindFunc: func(ctx context.Context, sid string) (Session, error) {
				return Session{
					SID: expectedSID,
					Data: SessionData{
						Passport: Passport{
							User: User{
								ID:        0,
								DiscordID: &expectedDiscordID,
							},
						},
					},
				}, nil
			},
			UserFromDiscordIDFunc: func(ctx context.Context, discordID string) (int32, error) {
				if discordID == expectedDiscordID {
					return expectedUserID, nil
				}
				return 0, errors.New(SESSION_UNAUTHORIZED)
			},
		}
		sm := NewSessionMiddleware(mockStore)

		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: "connect.sid", Value: cookie})
		rr := httptest.NewRecorder()

		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userID := r.Context().Value(USER_ID_KEY)
			if userID != expectedUserID {
				t.Fatalf("Expected UserID %v, got %v", expectedUserID, userID)
			}
		})

		handler := sm.ValidateCookie(nextHandler)
		handler.ServeHTTP(rr, req)
	})

	t.Run("Discord user without an account", func(t *testing.T) {
		mockStore := &MockSessionStore{
			FindFunc: func(context.Context, string) (Session, error) {
				return Session{Data: SessionData{Passport: Passport{User: User{DiscordID: &expectedDiscordID}}}}, nil
			},
			UserFromDiscordIDFunc: func(context.Context, string) (int32, error) {
				return 0, errors.New(SESSION_UNAUTHORIZED)
			},
		}
		sm := NewSessionMiddleware(mockStore)
		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: "connect.sid", Value: cookie})
		rr := httptest.NewRecorder()

		sm.ValidateCookie(func(http.ResponseWriter, *http.Request) {
			t.Error("Next handler should not have been called")
		}).ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Errorf("Expected status Unauthorized, got %v", rr.Code)
		}
	})

	t.Run("Banned user", func(t *testing.T) {
		mockStore := &MockSessionStore{
			FindFunc: func(context.Context, string) (Session, error) {
				return Session{Data: SessionData{Passport: Passport{User: User{ID: expectedUserID}}}}, nil
			},
			IsValidFunc: func(_ context.Context, sid string, userID int32) (bool, error) {
				if sid != expectedSID || userID != expectedUserID {
					t.Errorf("Checked session %q of user %d", sid, userID)
				}
				return false, nil
			},
		}
		sm := NewSessionMiddleware(mockStore)
		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: "connect.sid", Value: cookie})
		rr := httptest.NewRecorder()

		sm.ValidateCookie(func(http.ResponseWriter, *http.Request) {
			t.Error("Next handler should not have been called")
		}).ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Errorf("Expected status Unauthorized, got %v", rr.Code)
		}
	})

	t.Run("Unable to extract session id", func(t *testing.T) {
		mockStore := &MockSessionStore{
			FindFunc: func(ctx context.Context, sid string) (Session, error) {
				return Session{
					SID: "s9-fail",
				}, nil
			},
		}
		sm := NewSessionMiddleware(mockStore)

		req, err := http.NewRequest("GET", "/test", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: "connect.sid", Value: "s:BadCookie"})

		rr := httptest.NewRecorder()
		nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("Next handler should not have been called")
		})

		handler := sm.ValidateCookie(nextHandler)
		handler.ServeHTTP(rr, req)

		if status := rr.Code; status != http.StatusUnauthorized {
			t.Errorf("Handler returned wrong status code: got %v want %v", status, http.StatusUnauthorized)
		}

		if strings.TrimSpace(rr.Body.String()) != SESSION_UNAUTHORIZED {
			t.Errorf("Expected error message '%s', got '%s'.", SESSION_UNAUTHORIZED, rr.Body.String())
		}
	})

	t.Run("Invalid Session ID", func(t *testing.T) {
		mockStore := &MockSessionStore{
			FindFunc: func(ctx context.Context, sid string) (Session, error) {
				return Session{SID: "invalid-sid"}, errors.New(SESSION_ERROR)
			},
		}
		sm := NewSessionMiddleware(mockStore)

		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: "connect.sid", Value: expectedDiscordID})

		rr := httptest.NewRecorder()
		handler := sm.ValidateCookie(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		}))
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Errorf("Expected status Unauthorized, got %v", rr.Code)
		}
	})
}

// The queries of a handshake have one timeout together, which isn't there anymore
// for the connection.
func TestHandshakeDoesNotWaitForeverForTheDatabase(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	secret, err := testutil.SetRandomTestSecretKey()
	if err != nil {
		t.Fatal(err)
	}
	cookie, err := testutil.CreateSignedCookie("sid", secret)
	if err != nil {
		t.Fatal(err)
	}
	discordID := "9"
	for name, tt := range map[string]struct {
		each time.Duration
		want int
	}{
		"fast":          {time.Second, http.StatusOK},
		"slow together": {2 * time.Second, http.StatusUnauthorized},
		"stuck":         {time.Hour, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			captureLogger(t, slog.LevelInfo)
			synctest.Test(t, func(t *testing.T) {
				query := func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(tt.each):
						return nil
					}
				}
				sm := NewSessionMiddleware(&MockSessionStore{
					FindFunc: func(ctx context.Context, _ string) (Session, error) {
						return Session{Data: SessionData{Passport: Passport{User: User{DiscordID: &discordID}}}}, query(ctx)
					},
					UserFromDiscordIDFunc: func(ctx context.Context, _ string) (int32, error) { return 7, query(ctx) },
					IsValidFunc:           func(ctx context.Context, _ string, _ int32) (bool, error) { return true, query(ctx) },
				})
				r := httptest.NewRequest(http.MethodGet, "/", nil)
				r.AddCookie(&http.Cookie{Name: "connect.sid", Value: cookie})
				w := httptest.NewRecorder()
				start := time.Now()
				sm.ValidateCookie(func(_ http.ResponseWriter, r *http.Request) {
					if _, ok := r.Context().Deadline(); ok || r.Context().Value(USER_ID_KEY) != int32(7) {
						t.Error("the connection has the timeout of the queries, or not the user")
					}
				})(w, r)
				if w.Code != tt.want {
					t.Errorf("status %d, want %d", w.Code, tt.want)
				}
				if took := time.Since(start); took > handshakeTimeout {
					t.Errorf("took %v, want at most %v", took, handshakeTimeout)
				}
			})
		})
	}
}
