package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"aipmc/daemon"
	"aipmc/u"
)

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	once := fs.Bool("once", false, "run one sync+report cycle for each enabled project and exit")
	reportInterval := fs.Duration("report-interval", 60*time.Second, "heartbeat report interval per project")
	scanInterval := fs.Duration("scan-interval", 30*time.Second, "project registry rescan interval")
	reviewInterval := fs.Duration("review-interval", 30*time.Minute, "session analysis interval per project (0 disables)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return daemon.Run(ctx, daemon.Options{
		Once:           *once,
		ScanInterval:   *scanInterval,
		ReportInterval: *reportInterval,
		ReviewInterval: func() time.Duration {
			if *reviewInterval <= 0 {
				return -1
			}
			return *reviewInterval
		}(),
		Version: u.BuildVersion,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		},
	})
}
