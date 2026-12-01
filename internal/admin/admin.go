// Package admin backs the site owner's users dashboard (my-app
// /admin/users, which checks the admin and calls these with the internal
// secret + the admin's X-Clerk-User-Id — "/admin" is a user-scoped path in
// cmd/server/main.go, so nothing here is reachable without both):
//
//	GET /admin/overview          → totals + the latest activity of everyone
//	GET /admin/users             → every user with counts and last activity
//	GET /admin/users/{clerkId}   → everything stored about one user
//
// Read-only: it only SELECTs from the tables the other packages own.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"lumo-user-svc/internal/dbx"
)

type Service struct{ db dbx.Querier }

func New(db dbx.Querier) *Service { return &Service{db: db} }

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/overview", s.overview)
	mux.HandleFunc("GET /admin/users", s.users)
	mux.HandleFunc("GET /admin/users/{clerkId}", s.user)
}

// ---- types -----------------------------------------------------------------

type Totals struct {
	Users         int `json:"users"`
	New24h        int `json:"new24h"`
	New7d         int `json:"new7d"`
	Active24h     int `json:"active24h"`
	Active7d      int `json:"active7d"`
	WatchingNow   int `json:"watchingNow"` // player progress saved in the last 3 minutes
	Views         int `json:"views"`
	Plays         int `json:"plays"`
	Finished      int `json:"finished"`
	Watchlist     int `json:"watchlist"`
	Likes         int `json:"likes"`
	Playlists     int `json:"playlists"`
	Friendships   int `json:"friendships"`
	PendingInvite int `json:"pendingInvites"`
}

// Event is one line of the activity feed.
type Event struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"` // registered | viewed | watched | saved | liked | playlist | playlistItem | friends | request
	ClerkID string    `json:"clerkId"`
	Name    string    `json:"name"`
	Image   string    `json:"image,omitempty"`
	Title   string    `json:"title,omitempty"`
	Type    string    `json:"type,omitempty"`
	TmdbID  string    `json:"tmdbId,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	Other   string    `json:"other,omitempty"` // the other person (friends / request)
}

type UserRow struct {
	ClerkID      string     `json:"clerkId"`
	Name         string     `json:"name"`
	Email        string     `json:"email"`
	Image        string     `json:"image"`
	CreatedAt    time.Time  `json:"createdAt"`
	LastActivity *time.Time `json:"lastActivity"`
	Views        int        `json:"views"`
	Plays        int        `json:"plays"`
	Finished     int        `json:"finished"`
	Watchlist    int        `json:"watchlist"`
	Likes        int        `json:"likes"`
	Playlists    int        `json:"playlists"`
	Friends      int        `json:"friends"`
	WatchingNow  string     `json:"watchingNow,omitempty"` // title, when progress was saved < 3 min ago
}

type Item struct {
	At       time.Time `json:"at"`
	Title    string    `json:"title"`
	Type     string    `json:"type,omitempty"`
	TmdbID   string    `json:"tmdbId,omitempty"`
	Poster   string    `json:"poster,omitempty"`
	Rating   string    `json:"rating,omitempty"`
	Key      string    `json:"key,omitempty"` // watch progress key: movie:ID / tv:ID:S:E
	Seconds  float64   `json:"seconds,omitempty"`
	Duration float64   `json:"duration,omitempty"`
	Finished bool      `json:"finished,omitempty"`
}

type Playlist struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	IsPublic  bool      `json:"isPublic"`
	CreatedAt time.Time `json:"createdAt"`
	Items     []Item    `json:"items"`
}

type Person struct {
	ClerkID string    `json:"clerkId"`
	Name    string    `json:"name"`
	Email   string    `json:"email"`
	Image   string    `json:"image,omitempty"`
	Since   time.Time `json:"since"`
	Way     string    `json:"way,omitempty"` // requests: "sent" | "received"
}

type UserDetail struct {
	UserRow
	Subscription string     `json:"subscription"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	Viewed       []Item     `json:"viewed"`
	Progress     []Item     `json:"progress"`
	Watchlist    []Item     `json:"watchlistItems"`
	Liked        []Item     `json:"liked"`
	Playlists    []Playlist `json:"playlistsList"`
	Friends      []Person   `json:"friendsList"`
	Requests     []Person   `json:"requests"`
	Activity     []Event    `json:"activity"`
}

// ---- SQL -------------------------------------------------------------------

// lastActivitySQL: the latest timestamp a user left anywhere, per clerk_id.
const lastActivitySQL = `
	SELECT clerk_id, max(at) AS at FROM (
		SELECT clerk_id, viewed_at AS at FROM last_viewed_items
		UNION ALL SELECT clerk_id, updated_at FROM watch_progress
		UNION ALL SELECT clerk_id, added_at FROM watchlist_items
		UNION ALL SELECT clerk_id, liked_at FROM liked_items
		UNION ALL SELECT owner_id, updated_at FROM playlists
		UNION ALL SELECT user_a_id, created_at FROM friendships
		UNION ALL SELECT user_b_id, created_at FROM friendships
		UNION ALL SELECT requester_id, created_at FROM friend_requests
		-- created_at, not updated_at: webhooks and backfills touch updated_at.
		UNION ALL SELECT clerk_id, created_at FROM users
	) a GROUP BY clerk_id`

// feedSQL: every kind of event, newest first. $1 = optional clerk_id filter
// (” = everyone), $2 = limit.
const feedSQL = `
	SELECT at, kind, e.clerk_id, coalesce(nullif(u.display_name,''), split_part(u.email,'@',1), e.clerk_id), coalesce(u.profile_image_url,''),
	       coalesce(title,''), coalesce(type,''), coalesce(tmdb_id,''), coalesce(detail,''), coalesce(other,'')
	FROM (
		SELECT created_at AS at, 'registered' AS kind, clerk_id, NULL AS title, NULL AS type, NULL AS tmdb_id, NULL AS detail, NULL AS other FROM users
		UNION ALL SELECT viewed_at, 'viewed', clerk_id, title, type, tmdb_id, NULL, NULL FROM last_viewed_items
		UNION ALL SELECT updated_at, 'watched', clerk_id, title, split_part(progress_key, ':', 1), split_part(progress_key, ':', 2),
		       CASE WHEN finished THEN 'finished'
		            ELSE round(seconds/60)::text || ' / ' || coalesce(round(nullif(duration,0)/60)::text,'?') || ' мин' END
		       || CASE WHEN progress_key LIKE 'tv:%' THEN ' · С' || split_part(progress_key, ':', 3) || ' Е' || split_part(progress_key, ':', 4) ELSE '' END,
		       NULL FROM watch_progress
		UNION ALL SELECT added_at, 'saved', clerk_id, title, type, tmdb_id, NULL, NULL FROM watchlist_items
		UNION ALL SELECT liked_at, 'liked', clerk_id, title, type, tmdb_id, NULL, NULL FROM liked_items
		UNION ALL SELECT created_at, 'playlist', owner_id, name, NULL, NULL, CASE WHEN is_public THEN 'public' ELSE 'private' END, NULL FROM playlists
		UNION ALL SELECT i.added_at, 'playlistItem', p.owner_id, i.title, i.type, i.tmdb_id, p.name, NULL FROM playlist_items i JOIN playlists p ON p.id = i.playlist_id
		UNION ALL SELECT created_at, 'friends', user_a_id, NULL, NULL, NULL, NULL, coalesce(nullif(user_b_display_name,''), split_part(user_b_email,'@',1)) FROM friendships
		UNION ALL SELECT created_at, 'friends', user_b_id, NULL, NULL, NULL, NULL, coalesce(nullif(user_a_display_name,''), split_part(user_a_email,'@',1)) FROM friendships
		UNION ALL SELECT created_at, 'request', requester_id, NULL, NULL, NULL, 'sent', coalesce(nullif(addressee_display_name,''), split_part(addressee_email,'@',1)) FROM friend_requests
	) e
	LEFT JOIN users u ON u.clerk_id = e.clerk_id
	WHERE ($1 = '' OR e.clerk_id = $1) AND at IS NOT NULL
	ORDER BY at DESC
	LIMIT $2`

const usersSQL = `
	WITH la AS (` + lastActivitySQL + `),
	now_watching AS (
		SELECT DISTINCT ON (clerk_id) clerk_id, coalesce(title,'') AS title FROM watch_progress
		WHERE updated_at > now() - interval '3 minutes' ORDER BY clerk_id, updated_at DESC
	)
	SELECT u.clerk_id, coalesce(u.display_name,''), coalesce(u.email,''), coalesce(u.profile_image_url,''), u.created_at, la.at,
	       (SELECT count(*) FROM last_viewed_items x WHERE x.clerk_id = u.clerk_id),
	       (SELECT count(*) FROM watch_progress x WHERE x.clerk_id = u.clerk_id),
	       (SELECT count(*) FROM watch_progress x WHERE x.clerk_id = u.clerk_id AND x.finished),
	       (SELECT count(*) FROM watchlist_items x WHERE x.clerk_id = u.clerk_id),
	       (SELECT count(*) FROM liked_items x WHERE x.clerk_id = u.clerk_id),
	       (SELECT count(*) FROM playlists x WHERE x.owner_id = u.clerk_id),
	       (SELECT count(*) FROM friendships x WHERE x.user_a_id = u.clerk_id OR x.user_b_id = u.clerk_id),
	       coalesce(nw.title, '')
	FROM users u
	LEFT JOIN la ON la.clerk_id = u.clerk_id
	LEFT JOIN now_watching nw ON nw.clerk_id = u.clerk_id
	WHERE ($1 = '' OR u.clerk_id = $1)
	ORDER BY la.at DESC NULLS LAST, u.created_at DESC`

// ---- queries ---------------------------------------------------------------

func (s *Service) Totals(ctx context.Context) (Totals, error) {
	var t Totals
	err := s.db.QueryRow(ctx, `
		WITH la AS (`+lastActivitySQL+`)
		SELECT
			(SELECT count(*) FROM users),
			(SELECT count(*) FROM users WHERE created_at > now() - interval '24 hours'),
			(SELECT count(*) FROM users WHERE created_at > now() - interval '7 days'),
			(SELECT count(*) FROM la WHERE at > now() - interval '24 hours'),
			(SELECT count(*) FROM la WHERE at > now() - interval '7 days'),
			(SELECT count(DISTINCT clerk_id) FROM watch_progress WHERE updated_at > now() - interval '3 minutes'),
			(SELECT count(*) FROM last_viewed_items),
			(SELECT count(*) FROM watch_progress),
			(SELECT count(*) FROM watch_progress WHERE finished),
			(SELECT count(*) FROM watchlist_items),
			(SELECT count(*) FROM liked_items),
			(SELECT count(*) FROM playlists),
			(SELECT count(*) FROM friendships),
			(SELECT count(*) FROM friend_requests)`).Scan(
		&t.Users, &t.New24h, &t.New7d, &t.Active24h, &t.Active7d, &t.WatchingNow,
		&t.Views, &t.Plays, &t.Finished, &t.Watchlist, &t.Likes, &t.Playlists, &t.Friendships, &t.PendingInvite)
	return t, err
}

func (s *Service) Feed(ctx context.Context, clerkID string, limit int) ([]Event, error) {
	rows, err := s.db.Query(ctx, feedSQL, clerkID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		var e Event
		err := r.Scan(&e.At, &e.Kind, &e.ClerkID, &e.Name, &e.Image, &e.Title, &e.Type, &e.TmdbID, &e.Detail, &e.Other)
		return e, err
	})
}

func (s *Service) Users(ctx context.Context, clerkID string) ([]UserRow, error) {
	rows, err := s.db.Query(ctx, usersSQL, clerkID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (UserRow, error) {
		var u UserRow
		err := r.Scan(&u.ClerkID, &u.Name, &u.Email, &u.Image, &u.CreatedAt, &u.LastActivity,
			&u.Views, &u.Plays, &u.Finished, &u.Watchlist, &u.Likes, &u.Playlists, &u.Friends, &u.WatchingNow)
		return u, err
	})
}

func (s *Service) items(ctx context.Context, sql, clerkID string) ([]Item, error) {
	rows, err := s.db.Query(ctx, sql, clerkID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Item, error) {
		var it Item
		err := r.Scan(&it.At, &it.Title, &it.Type, &it.TmdbID, &it.Poster, &it.Rating, &it.Key, &it.Seconds, &it.Duration, &it.Finished)
		return it, err
	})
}

var ErrNotFound = errors.New("user not found")

func (s *Service) User(ctx context.Context, clerkID string) (*UserDetail, error) {
	list, err := s.Users(ctx, clerkID)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	d := &UserDetail{UserRow: list[0]}
	if err := s.db.QueryRow(ctx, `SELECT coalesce(subscription_type,''), updated_at FROM users WHERE clerk_id = $1`, clerkID).Scan(&d.Subscription, &d.UpdatedAt); err != nil {
		return nil, err
	}

	const cols = `, coalesce(title,''), coalesce(type,''), coalesce(tmdb_id,''), `
	if d.Viewed, err = s.items(ctx, `SELECT viewed_at`+cols+`coalesce(poster_url,''), coalesce(tmdb_rating,''), '', 0::float8, 0::float8, false
		FROM last_viewed_items WHERE clerk_id = $1 ORDER BY viewed_at DESC`, clerkID); err != nil {
		return nil, err
	}
	if d.Progress, err = s.items(ctx, `SELECT updated_at, coalesce(title,''), split_part(progress_key,':',1), split_part(progress_key,':',2), coalesce(image,''), '',
		progress_key, coalesce(seconds,0), coalesce(duration,0), finished
		FROM watch_progress WHERE clerk_id = $1 ORDER BY updated_at DESC`, clerkID); err != nil {
		return nil, err
	}
	if d.Watchlist, err = s.items(ctx, `SELECT added_at`+cols+`coalesce(poster_img_url,''), coalesce(tmdb_rating,''), '', 0::float8, 0::float8, false
		FROM watchlist_items WHERE clerk_id = $1 ORDER BY added_at DESC`, clerkID); err != nil {
		return nil, err
	}
	if d.Liked, err = s.items(ctx, `SELECT liked_at`+cols+`coalesce(poster_img_url,''), coalesce(tmdb_rating,''), '', 0::float8, 0::float8, false
		FROM liked_items WHERE clerk_id = $1 ORDER BY liked_at DESC`, clerkID); err != nil {
		return nil, err
	}

	rows, err := s.db.Query(ctx, `SELECT id::text, name, is_public, created_at FROM playlists WHERE owner_id = $1 ORDER BY created_at DESC`, clerkID)
	if err != nil {
		return nil, err
	}
	d.Playlists, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Playlist, error) {
		var p Playlist
		err := r.Scan(&p.ID, &p.Name, &p.IsPublic, &p.CreatedAt)
		return p, err
	})
	if err != nil {
		return nil, err
	}
	for i := range d.Playlists {
		if d.Playlists[i].Items, err = s.items(ctx, `SELECT added_at`+cols+`coalesce(poster_img_url,''), coalesce(tmdb_rating,''), '', 0::float8, 0::float8, false
			FROM playlist_items WHERE playlist_id = $1::uuid ORDER BY added_at DESC`, d.Playlists[i].ID); err != nil {
			return nil, err
		}
	}

	people := func(sql string) ([]Person, error) {
		rows, err := s.db.Query(ctx, sql, clerkID)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Person, error) {
			var p Person
			err := r.Scan(&p.ClerkID, &p.Name, &p.Email, &p.Image, &p.Since, &p.Way)
			return p, err
		})
	}
	// Names from users (current) when the person still exists, else the
	// snapshot stored on the friendship row.
	if d.Friends, err = people(`
		SELECT f.other, coalesce(nullif(u.display_name,''), nullif(f.name,''), split_part(f.email,'@',1)), coalesce(u.email, f.email, ''), coalesce(u.profile_image_url,''), f.created_at, ''
		FROM (
			SELECT user_b_id AS other, user_b_display_name AS name, user_b_email AS email, created_at FROM friendships WHERE user_a_id = $1
			UNION ALL SELECT user_a_id, user_a_display_name, user_a_email, created_at FROM friendships WHERE user_b_id = $1
		) f LEFT JOIN users u ON u.clerk_id = f.other ORDER BY f.created_at DESC`); err != nil {
		return nil, err
	}
	if d.Requests, err = people(`
		SELECT r.other, coalesce(nullif(u.display_name,''), nullif(r.name,''), split_part(r.email,'@',1)), coalesce(u.email, r.email, ''), coalesce(u.profile_image_url,''), r.created_at, r.way
		FROM (
			SELECT addressee_id AS other, addressee_display_name AS name, addressee_email AS email, created_at, 'sent' AS way FROM friend_requests WHERE requester_id = $1
			UNION ALL SELECT requester_id, requester_display_name, requester_email, created_at, 'received' FROM friend_requests WHERE addressee_id = $1
		) r LEFT JOIN users u ON u.clerk_id = r.other ORDER BY r.created_at DESC`); err != nil {
		return nil, err
	}

	if d.Activity, err = s.Feed(ctx, clerkID, 300); err != nil {
		return nil, err
	}
	return d, nil
}

// ---- handlers --------------------------------------------------------------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

func (s *Service) overview(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 150
	}
	totals, err := s.Totals(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	feed, err := s.Feed(r.Context(), "", limit)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"totals": totals, "feed": feed, "checked": time.Now().UTC()})
}

func (s *Service) users(w http.ResponseWriter, r *http.Request) {
	list, err := s.Users(r.Context(), "")
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, list)
}

func (s *Service) user(w http.ResponseWriter, r *http.Request) {
	d, err := s.User(r.Context(), r.PathValue("clerkId"))
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, d)
}
