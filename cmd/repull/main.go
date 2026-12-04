package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fanuelsen/repull/internal/docker"
	"github.com/fanuelsen/repull/internal/engine"
	"github.com/fanuelsen/repull/internal/notify"
	"github.com/fanuelsen/repull/internal/updater"
)

// maxIntervalSeconds caps --interval at one year. Beyond any sane polling
// cadence, and keeps the time.Duration multiplication far from int64
// overflow, which would produce a negative duration and panic the ticker.
const maxIntervalSeconds = 365 * 24 * 60 * 60

// version is set at build time via -ldflags.
var version = "dev"

// Environment variables provide the flag defaults, so an explicit flag
// always wins over its environment variable.
var (
	interval       = flag.Int("interval", envInt("REPULL_INTERVAL"), "Run every N seconds (0 = single run)")
	schedule       = flag.String("schedule", os.Getenv("REPULL_SCHEDULE"), "Run at specific time daily (HH:MM format, e.g., 23:00)")
	dryRun         = flag.Bool("dry-run", envBool("REPULL_DRY_RUN"), "Show what would be updated without making changes")
	cleanup        = flag.Bool("cleanup", envBool("REPULL_CLEANUP"), "Remove the replaced image after a successful update")
	dockerHost     = flag.String("docker-host", "", "Docker daemon socket (default: from DOCKER_HOST env)")
	discordWebhook = flag.String("discord-webhook", os.Getenv("REPULL_DISCORD_WEBHOOK"), "Discord webhook URL for notifications")
)

// envInt parses an integer environment variable for use as a flag default.
// An unset variable yields 0; an invalid value is fatal — silently falling
// back to 0 would turn a typo into an unintended single-run mode.
func envInt(name string) int {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Fatalf("[ERROR] Invalid %s %q: must be a number of seconds", name, v)
	}
	return n
}

// envBool parses a boolean environment variable for use as a flag default.
// An unset variable yields false; any value strconv.ParseBool does not accept
// (e.g. "yes", "on") is fatal — REPULL_DRY_RUN=True silently meaning false
// would turn an intended dry run into a live update.
func envBool(name string) bool {
	v := os.Getenv(name)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		log.Fatalf("[ERROR] Invalid %s %q: must be true or false", name, v)
	}
	return b
}

func main() {
	flag.Parse()

	// Flag parsing stops at the first non-flag word and ignores the rest:
	// "repull once --dry-run" would silently run live.
	if flag.NArg() > 0 {
		log.Fatalf("[ERROR] Unexpected argument %q (flags must start with --)", flag.Arg(0))
	}

	// Go silently falls back to UTC for a TZ it cannot load, which would
	// shift --schedule by hours on a typo.
	if tz := os.Getenv("TZ"); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			log.Fatalf("[ERROR] Invalid TZ %q: unknown time zone", tz)
		}
	}

	// Validate: interval and schedule are mutually exclusive
	if *interval > 0 && *schedule != "" {
		log.Fatal("[ERROR] Cannot use --interval and --schedule together")
	}

	// Validate: interval must be at least 60 seconds to avoid hammering
	// registries. Also catches negative values, which would otherwise fall
	// through to single-run mode silently.
	if *interval != 0 && *interval < 60 {
		log.Fatal("[ERROR] --interval must be at least 60 seconds (or 0 for a single run)")
	}
	if *interval > maxIntervalSeconds {
		log.Fatal("[ERROR] --interval must be at most one year (31536000 seconds)")
	}

	// Validate the schedule up front so a typo fails fast, before any Docker
	// connection or leftover cleanup happens.
	var targetTime time.Time
	if *schedule != "" {
		var err error
		targetTime, err = parseScheduleTime(*schedule)
		if err != nil {
			log.Fatalf("[ERROR] Invalid schedule format: %v (use HH:MM)", err)
		}
	}

	log.Printf("[INFO] Repull %s starting...", version)

	// Cancel the root context on SIGTERM/SIGINT (docker stop, Ctrl+C) so an
	// in-flight cycle aborts its pull and stops between groups. A recreation
	// already under way finishes on its own committed context instead of the
	// process bailing out between "old container stopped" and "new container
	// started", which would leave the service down (the daemon completes a
	// stop even when the request is abandoned).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	// Set DOCKER_HOST if provided via flag
	if *dockerHost != "" {
		os.Setenv("DOCKER_HOST", *dockerHost)
	}

	// Create Docker client
	cli, err := docker.NewClient()
	if err != nil {
		log.Fatalf("[ERROR] Failed to create Docker client: %v", err)
	}
	defer cli.Close()

	log.Println("[INFO] Connected to Docker daemon")

	// Remove containers left behind by a previous self-update.
	if !*dryRun {
		cleanupCtx, cleanupCancel := context.WithTimeout(ctx, 30*time.Second)
		removed, cleanupErr := docker.CleanupSelfUpdateLeftovers(cleanupCtx, cli, *cleanup)
		cleanupCancel()
		if cleanupErr != nil {
			log.Printf("[WARN] Failed to clean up self-update leftovers: %v", cleanupErr)
		} else if len(removed) > 0 {
			log.Printf("[INFO] Removed %d stale repull container(s): %s", len(removed), strings.Join(removed, ", "))
		}
	}

	// Create Discord notifier
	notifier, err := notify.NewDiscordNotifier(*discordWebhook)
	if err != nil {
		log.Fatalf("[ERROR] %v", err)
	}
	if notifier != nil {
		log.Println("[INFO] Discord notifications enabled")
	}

	if *dryRun {
		log.Println("[INFO] Running in DRY-RUN mode - no changes will be made")
	}
	if *cleanup {
		log.Println("[INFO] Cleanup enabled - replaced images will be removed after updates")
	}

	// Run based on mode
	if *schedule != "" {
		log.Printf("[INFO] Running in schedule mode (daily at %s)", *schedule)
		runSchedule(ctx, cli, notifier, targetTime)
	} else if *interval > 0 {
		log.Printf("[INFO] Running in loop mode (interval: %d seconds)", *interval)
		runLoop(ctx, cli, notifier)
	} else {
		log.Println("[INFO] Running in single-run mode")
		if err := runOnce(ctx, cli, notifier); err != nil {
			log.Fatalf("[ERROR] Update failed: %v", err)
		}
		log.Println("[INFO] Update complete")
	}
}

// runOnce performs a single update check and execution.
func runOnce(ctx context.Context, cli *engine.Client, notifier *notify.Notifier) error {
	// Listing and inspecting containers is fast; a short deadline prevents a
	// stalled Docker daemon from blocking the loop indefinitely. The update
	// work itself is bounded per group inside UpdateGroups, so one slow group
	// cannot eat the time budget of the others.
	listCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	// List running containers
	containers, err := docker.ListRunningContainers(listCtx, cli)
	if err != nil {
		return err
	}

	log.Printf("[INFO] Found %d running container(s)", len(containers))

	// Filter opted-in containers
	optedIn := updater.FilterOptedInContainers(containers)
	log.Printf("[INFO] Found %d opted-in container(s) (label: %s=true)", len(optedIn), updater.EnableLabel)

	if len(optedIn) == 0 {
		log.Println("[INFO] No containers opted in for auto-update")
		return nil
	}

	// Surface opt-ins that come from an image's own labels rather than the
	// operator (Docker merges image labels into container labels).
	updater.WarnImageProvidedOptIns(listCtx, cli, optedIn)

	// Group by compose service
	groups := updater.GroupByComposeService(optedIn)
	log.Printf("[INFO] Grouped into %d service(s)", len(groups))

	// Update groups. Deliberately not bound to the listing deadline above —
	// UpdateGroups applies its own per-group timeout. The root context still
	// flows through so a shutdown signal stops the cycle between groups.
	return updater.UpdateGroups(ctx, cli, groups, *dryRun, *cleanup, notifier)
}

// runLoop runs the update check in a loop at the specified interval until the
// context is canceled.
func runLoop(ctx context.Context, cli *engine.Client, notifier *notify.Notifier) {
	ticker := time.NewTicker(time.Duration(*interval) * time.Second)
	defer ticker.Stop()

	// Run immediately on start
	log.Println("[INFO] Running initial check...")
	if err := runOnce(ctx, cli, notifier); err != nil {
		log.Printf("[ERROR] Update failed: %v", err)
	}

	// Then run on interval
	for {
		select {
		case <-ctx.Done():
			log.Println("[INFO] Received shutdown signal, exiting")
			return
		case <-ticker.C:
			log.Printf("[INFO] Running scheduled check (interval: %d seconds)...", *interval)
			if err := runOnce(ctx, cli, notifier); err != nil {
				log.Printf("[ERROR] Update failed: %v", err)
			}
			log.Println("[INFO] Check complete, waiting for next interval...")
		}
	}
}

// runSchedule runs the update check daily at targetTime's wall-clock time
// until the context is canceled.
func runSchedule(ctx context.Context, cli *engine.Client, notifier *notify.Notifier, targetTime time.Time) {
	for {
		// Calculate time until next occurrence
		next := nextOccurrence(targetTime, time.Now())

		log.Printf("[INFO] Next run scheduled at %s (in %s)", next.Format("2006-01-02 15:04:05"), time.Until(next).Round(time.Second))

		// Sleep in short chunks and re-check the wall clock. Timers use the
		// monotonic clock, so a single long sleep overshoots the target when
		// the machine suspends or the clock is adjusted; chunked sleeping
		// keeps the run within a minute of the scheduled wall-clock time.
		for {
			remaining := time.Until(next)
			if remaining <= 0 {
				break
			}
			if remaining > time.Minute {
				remaining = time.Minute
			}
			select {
			case <-ctx.Done():
				log.Println("[INFO] Received shutdown signal, exiting")
				return
			case <-time.After(remaining):
			}
		}

		// Run update
		log.Printf("[INFO] Running scheduled check...")
		if err := runOnce(ctx, cli, notifier); err != nil {
			log.Printf("[ERROR] Update failed: %v", err)
		}
		log.Println("[INFO] Check complete")
	}
}

// parseScheduleTime parses "HH:MM" format
func parseScheduleTime(schedule string) (time.Time, error) {
	parts := strings.Split(schedule, ":")
	if len(parts) != 2 {
		return time.Time{}, fmt.Errorf("invalid format")
	}

	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return time.Time{}, fmt.Errorf("invalid hour")
	}

	minute, err := strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return time.Time{}, fmt.Errorf("invalid minute")
	}

	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location()), nil
}

// nextOccurrence calculates the next occurrence of target's wall-clock time
// strictly after now.
func nextOccurrence(target time.Time, now time.Time) time.Time {
	next := time.Date(now.Year(), now.Month(), now.Day(), target.Hour(), target.Minute(), 0, 0, now.Location())

	// If target time already passed today, schedule for tomorrow.
	// Day()+1 is calendar-aware: unlike Add(24h), it lands on the same
	// wall-clock time across DST transitions (where a day is 23 or 25 hours).
	if !next.After(now) {
		next = time.Date(now.Year(), now.Month(), now.Day()+1, target.Hour(), target.Minute(), 0, 0, now.Location())
	}

	return next
}
