// Command fakellm runs the test model server on its own.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/fakellm"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8499", "address to listen on")
	name := flag.String("name", "fake", "name it uses in replies")
	key := flag.String("key", "", "API key it requires")
	delay := flag.Duration("delay", 30*time.Millisecond, "pause between pieces of a reply")
	twins := flag.String("llamas", "", "addresses, separated by commas, for servers that act like llama.cpp and share a cache folder")
	flag.Parse()
	if *twins != "" {
		folder := &fakellm.Folder{}
		for i, a := range strings.Split(*twins, ",") {
			o := fakellm.Options{Name: fmt.Sprint("llama ", i+1), Delay: *delay, Llama: &fakellm.Llama{Quant: "Q8_0", Build: "b1", Folder: folder}}
			go func() { log.Fatal(http.ListenAndServe(a, fakellm.New(o))) }()
		}
	}
	log.Printf("%s listening on %s", *name, *addr)
	log.Fatal(http.ListenAndServe(*addr, fakellm.New(fakellm.Options{Name: *name, Key: *key, Delay: *delay})))
}
