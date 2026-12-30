package hubcore

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
)

func BenchmarkFavoriteStoreFavorites(b *testing.B) {
	for _, favorites := range []int{100, 10000} {
		b.Run(strconv.Itoa(favorites)+"_of_10000", func(b *testing.B) {
			store := NewFavoriteStore(filepath.Join(b.TempDir(), "index.db"))
			b.Cleanup(func() {
				if err := store.Close(); err != nil {
					b.Error(err)
				}
			})
			db, err := store.db()
			if err != nil {
				b.Fatal(err)
			}
			ctx := context.Background()
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			stmt, err := tx.PrepareContext(ctx, `INSERT INTO favorite(source, kind, id, favorited, decided_at) VALUES ('', 'session', ?, ?, 0)`)
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = stmt.Close() }()
			for i := range 10000 {
				if _, err := stmt.ExecContext(ctx, strconv.Itoa(i), i < favorites); err != nil {
					b.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			if _, err := store.Favorites(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := store.Favorites()
				if err != nil {
					b.Fatal(err)
				}
				if len(got) != favorites {
					b.Fatalf("favorites count = %d, want %d", len(got), favorites)
				}
			}
		})
	}
}
