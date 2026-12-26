// The app the integration test deploys. Variables tell it how to behave.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) > 1 { // as a release command: how long to take, and the exit code
		fmt.Println("migrating to", os.Getenv("BUILD"), "with", os.Getenv("TOKEN"))
		took, _ := time.ParseDuration(os.Args[1])
		code, _ := strconv.Atoi(os.Args[2])
		time.Sleep(took)
		os.Exit(code)
	}
	fmt.Println("starting", os.Getenv("BUILD"), os.Getenv("NOTE"))
	if os.Getenv("CRASH") != "" {
		fmt.Println("cannot use token", os.Getenv("TOKEN"))
		os.Exit(3)
	}
	if after, err := time.ParseDuration(os.Getenv("EXIT_AFTER")); err == nil {
		time.AfterFunc(after, func() {
			fmt.Println("lost the database")
			code, _ := strconv.Atoi(os.Getenv("EXIT_CODE"))
			os.Exit(code)
		})
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	port := os.Getenv("PORT")
	if port == "" {
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
				fmt.Println("tick", i, os.Getenv("NOTE"), os.Getenv("TOKEN"))
			}
		}
	}
	delay, _ := time.ParseDuration(os.Getenv("HEALTHY_AFTER"))
	ready := time.Now().Add(delay)
	http.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if os.Getenv("SICK") != "" || time.Now().Before(ready) {
			http.Error(w, "sick", http.StatusInternalServerError)
		}
	})
	http.HandleFunc("GET /exit", func(http.ResponseWriter, *http.Request) { os.Exit(1) })
	http.HandleFunc("GET /env/{name}", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, os.Getenv(r.PathValue("name"))) })
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond) // so a switch always meets requests in flight
		host, _ := os.Hostname()
		fmt.Fprint(w, os.Getenv("BUILD"), " ", os.Getenv("NOTE"), " ", host)
	})
	srv := &http.Server{Addr: ":" + port}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	fmt.Println(srv.ListenAndServe())
}
