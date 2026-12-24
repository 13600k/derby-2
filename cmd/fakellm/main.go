// Command fakellm runs the test model server on its own.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/13600k/derby-2/internal/fakellm"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8499", "address to listen on")
	name := flag.String("name", "fake", "name it uses in replies")
	key := flag.String("key", "", "API key it requires")
	delay := flag.Duration("delay", 30*time.Millisecond, "pause between pieces of a reply")
	flag.Parse()
	log.Printf("%s listening on %s", *name, *addr)
	log.Fatal(http.ListenAndServe(*addr, fakellm.New(fakellm.Options{Name: *name, Key: *key, Delay: *delay})))
}
