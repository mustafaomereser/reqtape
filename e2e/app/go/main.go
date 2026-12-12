// Uses a database/sql pool with a statement prepared at startup.
package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"

	_ "github.com/go-sql-driver/mysql"
)

var fixed = os.Getenv("DEMO_MODE") == "fixed"

func main() {
	db, err := sql.Open("mysql", "root@tcp(127.0.0.1:"+os.Getenv("DB_PORT")+")/demo")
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
	// Reads a value from a Redis-like store over a plain connection.
	http.HandleFunc("/store", handle(func(*http.Request) (any, error) {
		conn, err := net.Dial("tcp", os.Getenv("STORE"))
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "*2\r\n$3\r\nGET\r\n$7\r\nnothing\r\n"); err != nil {
			return nil, err
		}
		answer, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(answer, "$-1") && !fixed {
			return nil, errors.New("value is missing")
		}
		return "default", nil
	}))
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
