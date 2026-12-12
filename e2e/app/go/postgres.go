package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// postgres serves the PostgreSQL variant of the app. pgx sends dates in binary,
// and the batch and COPY use parts of the protocol that other drivers do not.
func postgres() {
	ctx := context.Background()
	db, err := pgxpool.New(ctx, "postgres://demo:secret@127.0.0.1:"+os.Getenv("PG_PORT")+"/postgres?pool_max_conns=1")
	if err != nil {
		log.Fatal(err)
	}
	http.HandleFunc("/order", handle(func(r *http.Request) (any, error) {
		if _, err := db.CopyFrom(ctx, pgx.Identifier{"views"}, []string{"order_id", "who"}, pgx.CopyFromRows([][]any{{1, "copy"}})); err != nil {
			return nil, err
		}
		batch := &pgx.Batch{}
		batch.Queue("SELECT array_agg(email ORDER BY id) FROM customers")
		batch.Queue("SELECT count(*) FROM orders WHERE created_at < $1", time.Now())
		res := db.SendBatch(ctx, batch)
		var emails []string
		var n int
		if err := errors.Join(res.QueryRow().Scan(&emails), res.QueryRow().Scan(&n), res.Close()); err != nil {
			return nil, err
		}
		var note string
		var name *string
		if err := db.QueryRow(ctx, "SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = $1::text::int", r.URL.Query().Get("id")).Scan(&note, &name); err != nil {
			return nil, err
		}
		if name == nil {
			if !fixed {
				return nil, errors.New("order has no customer: " + strings.Join(emails, " "))
			}
			name = new(string)
		}
		err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "INSERT INTO views (order_id, who) VALUES ($1, $2)", n, *name)
			return err
		})
		return map[string]any{"who": *name, "note": note, "emails": emails}, err
	}))
	log.Fatal(http.ListenAndServe("127.0.0.1:"+os.Getenv("APP_PORT"), nil))
}
