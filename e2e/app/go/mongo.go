package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func mongoRoutes(url string) {
	client, err := mongo.Connect(options.Client().ApplyURI(url))
	if err != nil {
		log.Fatal(err)
	}
	db := client.Database("demo")
	http.HandleFunc("/doc", handle(func(r *http.Request) (any, error) {
		ctx := r.Context()
		if _, err := db.Collection("customers").UpdateOne(ctx, bson.M{"_id": "ada"},
			bson.M{"$set": bson.D{{Key: "email", Value: "ada@example.com"}, {Key: "at", Value: time.Now()}}}, options.UpdateOne().SetUpsert(true)); err != nil {
			return nil, err
		}
		if err := client.UseSession(ctx, func(ctx context.Context) error {
			_, err := mongo.SessionFromContext(ctx).WithTransaction(ctx, func(ctx context.Context) (any, error) {
				return db.Collection("views").InsertMany(ctx, []any{bson.D{{Key: "by", Value: "ada@example.com"}, {Key: "at", Value: time.Now()}}, bson.M{"by": "x"}})
			})
			return err
		}); err != nil {
			return nil, err
		}
		var seen []bson.M
		cursor, err := db.Collection("customers").Find(ctx, bson.M{"at": bson.M{"$lte": time.Now()}})
		if err == nil {
			err = cursor.All(ctx, &seen)
		}
		if err != nil || len(seen) == 0 {
			return nil, errors.Join(err, errors.New("no customers"))
		}
		var order struct{ Name string }
		err = db.Collection("orders").FindOne(ctx, bson.M{"_id": r.URL.Query().Get("id")}).Decode(&order)
		if errors.Is(err, mongo.ErrNoDocuments) && fixed {
			return "deleted", nil
		}
		return strings.ToUpper(order.Name), err
	}))
}
