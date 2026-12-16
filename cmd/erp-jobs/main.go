package main

import (
	"context"
	"flag"
	"log"
	"os"
	"time"

	platformserviceauth "github.com/alvor-technologies/iag-platform-go/serviceauth"

	"iag-erp/backend/internal/config"
	"iag-erp/backend/internal/db"
	"iag-erp/backend/internal/employeesync"
	"iag-erp/backend/internal/notify"
	"iag-erp/backend/internal/store"
)

func main() {
	leaveReconcile := flag.Bool("leave-reconcile", false, "Reconcile employee on_leave status from approved leave dates")
	birthdayReminders := flag.Bool("birthday-reminders", false, "Send birthday reminder emails (employee, manager, HR)")
	leaveDaemon := flag.Bool("daemon", false, "Run leave reconcile hourly")
	birthdayDaemon := flag.Bool("birthday-daemon", false, "Run birthday reminders daily at 08:00 UTC")
	employeeGroupSync := flag.Bool("employee-group-sync", false, "Push HR's whole working roster to auth's employee group once (backfill), then exit")
	listSkipped := flag.Bool("list-skipped", false, "With -employee-group-sync: print the roster entries auth has no account for")
	flag.Parse()

	ctx := context.Background()
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	pool, err := db.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer pool.Close()

	st := store.New(pool)

	if *employeeGroupSync {
		runEmployeeGroupSync(ctx, st, cfg, *listSkipped)
		return
	}

	if *leaveReconcile || (*leaveDaemon && !*birthdayReminders) {
		runLeaveReconcile(ctx, st)
		if !*leaveDaemon {
			if !*birthdayReminders && !*birthdayDaemon {
				return
			}
		}
	}

	if *birthdayReminders {
		runBirthdayReminders(ctx, st, cfg)
		if !*birthdayDaemon && !*leaveDaemon {
			return
		}
	}

	if *leaveDaemon {
		go func() {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for range ticker.C {
				runLeaveReconcile(ctx, st)
			}
		}()
	}

	if *birthdayDaemon {
		for {
			sleepUntilNextUTC(8, 0)
			runBirthdayReminders(ctx, st, cfg)
		}
	}

	if !*leaveReconcile && !*birthdayReminders && !*leaveDaemon && !*birthdayDaemon {
		runLeaveReconcile(ctx, st)
	}
}

func runLeaveReconcile(ctx context.Context, st *store.Store) {
	n, err := st.ReconcileAllEmployeeLeaveStatuses(ctx)
	if err != nil {
		log.Printf("leave reconcile failed: %v", err)
		os.Exit(1)
	}
	log.Printf("leave reconcile: updated %d employees", n)
}

func runBirthdayReminders(ctx context.Context, st *store.Store, cfg *config.Config) {
	pub := notify.New(notify.Config{
		Brokers:  cfg.KafkaBrokers,
		ClientID: cfg.KafkaClientID,
		Topic:    cfg.KafkaNotificationsTopic,
	})
	defer pub.Close()
	if !pub.Enabled() {
		log.Fatal("birthday reminders require KAFKA_BROKERS")
	}
	result, err := st.SendBirthdayReminders(ctx, pub, cfg)
	if err != nil {
		log.Printf("birthday reminders failed: %v", err)
		os.Exit(1)
	}
	log.Printf("birthday reminders: matched=%d sent=%d", result.EmployeesMatched, result.Sent)
}

func sleepUntilNextUTC(hour, minute int) {
	now := time.Now().UTC()
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, time.UTC)
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	time.Sleep(time.Until(next))
}

// runEmployeeGroupSync is the one-off backfill: it pushes the whole working
// roster to auth's employee group and reports what changed.
func runEmployeeGroupSync(ctx context.Context, st *store.Store, cfg *config.Config, listSkipped bool) {
	if cfg.ServiceClientSecret == "" {
		log.Fatal("employee group sync requires SERVICE_CLIENT_SECRET")
	}
	client := platformserviceauth.NewClient(platformserviceauth.Options{
		TokenURL:     cfg.AuthTokenURL,
		ClientID:     cfg.ServiceClientID,
		ClientSecret: cfg.ServiceClientSecret,
		Audience:     "iag.authentication",
	})
	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := employeesync.New(st, client, cfg.JWTIssuer).Push(pctx)
	if err != nil {
		log.Printf("employee group sync failed: %v", err)
		os.Exit(1)
	}
	log.Printf("employee group sync: roster=%d added=%d removed=%d unchanged=%d no_login=%d no_identity=%d",
		res.People, res.Added, res.Removed, res.Unchanged,
		len(res.Skipped.Emails)+len(res.Skipped.UserIDs), res.WithoutIdentity)
	if listSkipped {
		for _, e := range res.Skipped.Emails {
			log.Printf("no login in auth: %s", e)
		}
		for _, id := range res.Skipped.UserIDs {
			log.Printf("no login in auth (user id): %s", id)
		}
	}
}
