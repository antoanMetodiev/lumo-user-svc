package users

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"lumo-user-svc/internal/models"
)

// A real Postgres, local only:
//
//	docker run -d --rm --name users-test -e POSTGRES_PASSWORD=pw -p 15433:5432 postgres:16
//	USERS_TEST_DATABASE_URL=postgres://postgres:pw@localhost:15433/postgres go test ./internal/users/ -run Widen -v
func TestWidenTextColumnsAcceptsLongClerkImageURLs(t *testing.T) {
	raw := os.Getenv("USERS_TEST_DATABASE_URL")
	if raw == "" || testing.Short() {
		t.Skip("USERS_TEST_DATABASE_URL not set")
	}
	if u, err := url.Parse(raw); err != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		t.Fatal("USERS_TEST_DATABASE_URL must be a local throwaway database")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// The table as Hibernate created it.
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS users;
		CREATE TABLE users (clerk_id varchar(255) PRIMARY KEY, email varchar(255) NOT NULL UNIQUE,
			display_name varchar(255), profile_image_url varchar(255), subscription_type varchar(255),
			created_at timestamp(6), updated_at timestamp(6));
		INSERT INTO users VALUES ('user_old', 'old@example.com', 'Old', 'https://img.example/short', 'REGULAR', now(), now());`); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(pool)

	longURL := "https://img.clerk.com/" + strings.Repeat("eyJ0eXBlIjoicHJveHkiLCJzcmMiOi", 20)
	name := "Long"
	u := &models.User{ClerkID: "user_long", Email: "long@example.com", DisplayName: &name, ProfileImageURL: &longURL,
		SubscriptionType: models.SubscriptionRegular, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := repo.Upsert(ctx, u); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("before: want 'value too long', got %v", err)
	}

	for i := 0; i < 2; i++ { // the second run must be a no-op
		if err := repo.WidenTextColumns(ctx); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	var varcharCols int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'users'
		AND column_name IN ('email', 'display_name', 'profile_image_url') AND data_type = 'character varying'`).Scan(&varcharCols); err != nil {
		t.Fatal(err)
	}
	if varcharCols != 0 {
		t.Fatalf("%d columns still varchar", varcharCols)
	}

	if err := repo.Upsert(ctx, u); err != nil {
		t.Fatalf("after: %v", err)
	}
	got, err := repo.FindByClerkID(ctx, "user_long")
	if err != nil || got == nil || *got.ProfileImageURL != longURL {
		t.Fatalf("got %+v, %v", got, err)
	}
	// Old rows and the unique email are untouched.
	if old, _ := repo.FindByClerkID(ctx, "user_old"); old == nil || old.Email != "old@example.com" {
		t.Fatalf("old row: %+v", old)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (clerk_id, email) VALUES ('dup', 'old@example.com')`); err == nil {
		t.Fatal("email lost its unique index")
	}
}
