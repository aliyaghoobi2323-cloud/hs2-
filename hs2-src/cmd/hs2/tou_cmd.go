package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// touCmd is `hs2 tou run|check -c FILE`: the TCP-over-UDP carrier (package
// tou). It shares nothing with a running tunnel but the binary, so restarting
// or upgrading hs2 leaves it alone, and without it hs2 is unchanged.
func touCmd(args []string) {
	usage := func() {
		fmt.Fprintln(os.Stderr, "usage: hs2 tou run -c FILE [-watch] | hs2 tou check -c FILE")
		os.Exit(2)
	}
	if len(args) == 0 || args[0] != "run" && args[0] != "check" {
		usage()
	}
	fs := flag.NewFlagSet("tou "+args[0], flag.ExitOnError)
	file := fs.String("c", "", "config file")
	watch := fs.Bool("watch", false, "run: follow changes of the file (hs2 writes it for the load balancer; it may be missing)")
	fs.Parse(args[1:])
	if *file == "" || fs.NArg() > 0 {
		usage()
	}
	if args[0] == "run" {
		startPprof() // only with HS2_PPROF
	}
	if *watch && args[0] == "run" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := tou.Watch(ctx, *file, log.Printf); err != nil {
			log.Fatal("tou: ", err)
		}
		return
	}
	c, key, err := tou.LoadConfig(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tou:", err)
		os.Exit(1)
	}
	if args[0] == "check" {
		fmt.Printf("ok: %d path(s)\n", len(c.Paths))
		return
	}
	// a path is a few loops that hand packets on: more running threads only add
	// wake-ups (measured: a third more CPU at 400 Mbit/s with 20 cores free)
	if os.Getenv("GOMAXPROCS") == "" {
		runtime.GOMAXPROCS(min(runtime.NumCPU(), len(c.Paths)+1))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := tou.Run(ctx, c, key, log.Printf); err != nil {
		log.Fatal("tou: ", err)
	}
}
