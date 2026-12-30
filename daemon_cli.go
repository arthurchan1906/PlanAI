package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"aipmc/daemon"
	pmdb "aipmc/db"
	"aipmc/store"
	"aipmc/u"

	"golang.org/x/term"
)

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	once := fs.Bool("once", false, "run one sync+report cycle for each enabled project and exit")
	reportInterval := fs.Duration("report-interval", 60*time.Second, "heartbeat report interval per project")
	scanInterval := fs.Duration("scan-interval", 30*time.Second, "project registry rescan interval")
	reviewInterval := fs.Duration("review-interval", 30*time.Minute, "session analysis interval per project (0 disables)")
	profileFlag := fs.String("profile", "", "credential profile (default: AIPMC_CREDENTIALS_PROFILE or default)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	profile := strings.TrimSpace(*profileFlag)
	if profile == "" {
		profile = strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE"))
	}
	if profile == "" {
		profile = "default"
	}
	if strings.TrimSpace(*profileFlag) != "" {
		os.Setenv("AIPMC_CREDENTIALS_PROFILE", profile)
	}
	// The daemon performs sync + heartbeat + summaries on its own; unlock the
	// encrypted credential store once up front (the recommended `sync token
	// set` path stores the sync token only in that encrypted store).
	if err := unlockDaemonCredentials(profile); err != nil {
		return err
	}
	// Replay any hook-captured messages spooled during a sync bind maintenance
	// window before the daemon starts its loops.
	if err := store.FlushDiscussionSpool(); err != nil {
		fmt.Fprintf(os.Stderr, "aipmc daemon: discussion spool flush warning: %v\n", err)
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

// unlockDaemonCredentials unlocks the encrypted credential store for the
// daemon using the same sources as serve/proxy (AIPMC_MASTER_PASSWORD_FD,
// AIPMC_MASTER_PASSWORD, or an interactive prompt). When no password source
// and no terminal are available it fails fast with an actionable error.
func unlockDaemonCredentials(profile string) error {
	if pmdb.IsUnlocked() || !pmdb.CredentialsExistForProfile(profile) {
		return nil
	}
	if os.Getenv("AIPMC_MASTER_PASSWORD_FD") != "" ||
		os.Getenv("AIPMC_MASTER_PASSWORD") != "" ||
		term.IsTerminal(int(os.Stdin.Fd())) {
		loadCredentialsOnStartup(profile)
		return nil
	}
	return fmt.Errorf("credential store for profile %q is locked: set AIPMC_MASTER_PASSWORD or AIPMC_MASTER_PASSWORD_FD, or run in a terminal to unlock", profile)
}
