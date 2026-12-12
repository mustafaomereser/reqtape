// Uses a database/sql pool with a statement prepared at startup.
package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

var fixed = os.Getenv("DEMO_MODE") == "fixed"

func main() {
	if os.Getenv("PG_PORT") != "" {
		postgres()
	}
	db, err := sql.Open("mysql", "root:"+os.Getenv("DB_PASSWORD")+"@tcp(127.0.0.1:"+os.Getenv("DB_PORT")+")/demo")
	if err != nil {
		log.Fatal(err)
	}
	get, err := db.Prepare("SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ?")
	if err != nil {
		log.Fatal(err)
	}
	http.HandleFunc("/order", handle(func(r *http.Request) (any, error) {
		var note string
		var name *string
		id := r.URL.Query().Get("id")
		if err := get.QueryRow(id).Scan(&note, &name); err != nil {
			return nil, err
		}
		if name == nil {
			if !fixed {
				return nil, errors.New("order has no customer")
			}
			name = new(string)
			*name = "deleted"
		}
		who := strings.ToUpper(*name)
		_, err := db.Exec("INSERT INTO views (order_id, who) VALUES (?, ?)", id, who)
		return map[string]string{"who": who, "note": note}, err
	}))
	http.HandleFunc("/pay", handle(func(*http.Request) (any, error) {
		res, err := http.Post(os.Getenv("API_URL")+"/charge", "application/json", strings.NewReader(`{"amount":5}`))
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		var answer struct{ Charge *struct{ ID string } }
		if err := json.NewDecoder(res.Body).Decode(&answer); err != nil {
			return nil, err
		}
		if answer.Charge == nil {
			if !fixed {
				return nil, errors.New("no charge in answer")
			}
			return "DECLINED", nil
		}
		return strings.ToUpper(answer.Charge.ID), nil
	}))
	// The client connects on first use and keeps the connection.
	store := redis.NewClient(&redis.Options{Addr: os.Getenv("STORE"), Password: "redis-hunter2", PoolSize: 1, MaxRetries: -1})
	http.HandleFunc("/store", handle(func(r *http.Request) (any, error) {
		ctx := r.Context()
		if err := store.HSet(ctx, "user", "email", "ada@example.com", "seen", time.Now().Unix()).Err(); err != nil {
			return nil, err
		}
		if _, err := store.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Incr(ctx, "visits")
			p.HGetAll(ctx, "user")
			return nil
		}); err != nil {
			return nil, err
		}
		if user, err := store.HGetAll(ctx, "user").Result(); err != nil || user["email"] == "" {
			return nil, errors.Join(err, errors.New("no email"))
		}
		v, err := store.Get(ctx, r.URL.Query().Get("key")).Result()
		if errors.Is(err, redis.Nil) && fixed {
			return "default", nil
		}
		return v, err
	}))
	if url := os.Getenv("MONGO"); url != "" {
		mongoRoutes(url)
	}
	log.Fatal(http.ListenAndServe("127.0.0.1:"+os.Getenv("APP_PORT"), nil))
}

func handle(f func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := f(r)
		if err != nil {
			log.Print(err)
			http.Error(w, "error", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(v)
	}
}
