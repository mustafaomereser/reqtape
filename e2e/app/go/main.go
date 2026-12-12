// database/sql havuzu ve baştan hazırlanmış deyimler kullanan örnek.
package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"

	_ "github.com/go-sql-driver/mysql"
)

func main() {
	db, err := sql.Open("mysql", "root@tcp(127.0.0.1:"+os.Getenv("DB_PORT")+")/demo")
	if err != nil {
		log.Fatal(err)
	}
	get, err := db.Prepare("SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ?")
	if err != nil {
		log.Fatal(err)
	}
	http.HandleFunc("/order", func(w http.ResponseWriter, r *http.Request) {
		var note string
		var name *string
		id := r.URL.Query().Get("id")
		err := get.QueryRow(id).Scan(&note, &name)
		if err == nil && name == nil && os.Getenv("DEMO_MODE") == "fixed" {
			s := "silinmiş"
			name = &s
		}
		if err != nil || name == nil {
			log.Print("müşteri yok: ", err)
			http.Error(w, "hata", 500)
			return
		}
		who := strings.ToUpper(*name)
		if _, err := db.Exec("INSERT INTO views (order_id, who) VALUES (?, ?)", id, who); err != nil {
			log.Print(err)
			http.Error(w, "hata", 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"who": who, "note": note})
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:"+os.Getenv("APP_PORT"), nil))
}
