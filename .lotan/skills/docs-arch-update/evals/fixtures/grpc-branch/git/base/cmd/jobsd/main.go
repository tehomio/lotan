// Command jobsd serves the jobs HTTP API and runs the queue workers.
package main

import (
	"log"
	"net/http"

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
	log.Fatal(http.ListenAndServe(":8080", httpapi.New(st, q)))
}
