// Command jobsd serves the jobs HTTP and gRPC APIs and runs the queue workers.
package main

import (
	"log"
	"net/http"

	"example.com/jobs/internal/grpcapi"
	"example.com/jobs/internal/httpapi"
	"example.com/jobs/internal/queue"
	"example.com/jobs/internal/store"
)

func main() {
	st, err := store.Open("jobs.db")
	if err != nil {
		log.Fatal(err)
	}
	q := queue.New(st, 4)
	go q.Run()
	go func() {
		g := grpcapi.New(st, q)
		log.Fatal(g.ListenAndServe(":9090", "tls/server.crt", "tls/server.key", "tls/clients-ca.crt"))
	}()
	log.Fatal(http.ListenAndServe(":8080", httpapi.New(st, q)))
}
