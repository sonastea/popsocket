package popsocket

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/sonastea/popsocket/pkg/config"
	"github.com/sonastea/popsocket/pkg/util"
)

// handshakeTimeout is how long all queries before a connection can take together.
// The timeouts of the HTTP server don't stop them.
const handshakeTimeout = 5 * time.Second

type contextKey string

const (
	DISCORD_ID_KEY contextKey = "discordID"
	USER_ID_KEY    contextKey = "userID"
	SID_KEY        contextKey = "SID"
)

type SessionMiddleware struct {
	sessionStore SessionStore
	// connects limits connections by session, a restart of the server makes all
	// tabs connect again.
	connects *rateLimiter[string]
}

// NewSessionMiddleware returns an instance of SessionMiddleware.
func NewSessionMiddleware(store SessionStore) SessionMiddleware {
	return SessionMiddleware{
		sessionStore: store,
		connects:     newRateLimiter[string](1, 40),
	}
}

// ValidateCookie checks and verifies the session id cookie is present
// and legitimate before handing over to the next chain of HandlerFunc.
func (sm *SessionMiddleware) ValidateCookie(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := sm.checkCookiePresence(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}

		sid, err := sm.extractSessionID(cookie)
		if err != nil {
			http.Error(w, SESSION_UNAUTHORIZED, http.StatusUnauthorized)
			return
		}

		// Before any query. The session id is signed, so it can't be made up to
		// avoid the limit or to use up the one of somebody else.
		if !sm.connects.allow(sid, time.Now()) {
			// Debug, nothing limits how many of these there are.
			Logger().LogAttrs(r.Context(), slog.LevelDebug, "connection rejected", slog.String(errorTypeKey, errRateLimited))
			tooManyRequests(w)
			return
		}

		ctx := r.Context()
		// Only for the queries, and not for what comes after them.
		queryCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
		defer cancel()
		session, err := sm.sessionStore.Find(queryCtx, sid)
		if err != nil {
			logSessionFailure(ctx, "session lookup failed", err)
			http.Error(w, SESSION_UNAUTHORIZED, http.StatusUnauthorized)
			return
		}

		ctx = sm.bindToContext(ctx, queryCtx, session, sid)
		userID, ok := ctx.Value(USER_ID_KEY).(int32)
		if !ok {
			http.Error(w, SESSION_UNAUTHORIZED, http.StatusUnauthorized)
			return
		}

		// Rejects banned users, their session can still exist.
		if valid, err := sm.sessionStore.IsValid(queryCtx, sid, userID); err != nil || !valid {
			if err != nil {
				logSessionFailure(ctx, "session validation failed", err, userIDAttr(userID))
			}
			http.Error(w, SESSION_UNAUTHORIZED, http.StatusUnauthorized)
			return
		}

		next(w, r.WithContext(ctx))
	}
}

// logSessionFailure makes failures visible that are a 401 for the client, like a
// missing or expired session. Those aren't logged.
func logSessionFailure(ctx context.Context, msg string, err error, attrs ...slog.Attr) {
	if isMissingSession(err) {
		return
	}
	Logger().LogAttrs(ctx, failureLevel(err, slog.LevelError), msg, append(attrs, ErrorAttr(err))...)
}

func tooManyRequests(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
}

// bindToContext adds the client's session data and sid
// (session id in database) to the request context. Queries use queryCtx.
func (sm *SessionMiddleware) bindToContext(ctx, queryCtx context.Context, session Session, sid string) context.Context {
	if session.Data.Passport.User.ID != 0 {
		ctx = context.WithValue(ctx, USER_ID_KEY, session.Data.Passport.User.ID)
	} else if session.Data.Passport.User.DiscordID != nil {
		discordID := *session.Data.Passport.User.DiscordID
		userID, err := sm.sessionStore.UserFromDiscordID(queryCtx, discordID)
		if err == nil {
			ctx = context.WithValue(ctx, USER_ID_KEY, userID)
			ctx = context.WithValue(ctx, DISCORD_ID_KEY, discordID)
		} else {
			logSessionFailure(ctx, "discord user lookup failed", err)
		}
	}

	ctx = context.WithValue(ctx, SID_KEY, sid)

	return ctx
}

// checkCookiePresence only checks that the http.Request has the proper session cookie.
func (sm *SessionMiddleware) checkCookiePresence(r *http.Request) (string, error) {
	cookie, err := r.Cookie("connect.sid")
	if err != nil || cookie.Value == "" {
		return "", errors.New(SESSION_MISSING_COOKIE)
	}

	return cookie.Value, nil
}

// extractSessionID accepts the cookie value to decode it to return the client's sid or errors.
func (sm *SessionMiddleware) extractSessionID(cookie string) (string, error) {
	sid, err := util.DecodeCookie(cookie, config.ENV.SESSION_SECRET_KEY.Value)
	if err != nil {
		return "", errors.New(SESSION_UNAUTHORIZED)
	}

	return sid, nil
}
