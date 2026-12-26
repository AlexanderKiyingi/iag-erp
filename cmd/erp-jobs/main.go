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
	"iag-erp/backend/internal/switches"
)

func main() {
	leaveReconcile := flag.Bool("leave-reconcile", false, "Reconcile employee on_leave status from approved leave dates")
	birthdayReminders := flag.Bool("birthday-reminders", false, "Send today's celebration messages now (birthdays, anniversaries, holidays), if HR has switched them on. The server already does this hourly.")
	leaveDaemon := flag.Bool("daemon", false, "Run leave reconcile hourly")
	birthdayDaemon := flag.Bool("birthday-daemon", false, "Run celebration messages hourly. Not needed: the server already does this.")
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
		runCelebrations(ctx, st, cfg, true)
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
			time.Sleep(time.Hour)
			runCelebrations(ctx, st, cfg, false)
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

// runCelebrations sends today's celebration messages. The log in the
// database keeps it from sending anything the server already sent.
func runCelebrations(ctx context.Context, st *store.Store, cfg *config.Config, force bool) {
	// HR may have changed the department in the HR app's Settings.
	sw := switches.New(st.Pool(), map[string]string{switches.KeyHRDepartment: cfg.HRBirthdayDepartmentCode})
	if err := sw.Refresh(ctx); err != nil {
		log.Printf("reading the HR department saved in the HR app (using HR_BIRTHDAY_DEPARTMENT_CODE): %v", err)
	}
	st.SetHRDepartment(sw.Value(switches.KeyHRDepartment))
	pub := notify.New(notify.Config{
		Brokers:  cfg.KafkaBrokers,
		ClientID: cfg.KafkaClientID,
		Topic:    cfg.KafkaNotificationsTopic,
	})
	defer pub.Close()
	result, err := st.SendCelebrations(ctx, pub, time.Now(), force)
	if err != nil {
		log.Printf("celebrations failed: %v", err)
		os.Exit(1)
	}
	log.Printf("celebrations %s: skipped=%q birthdays=%d anniversaries=%d holidays=%d notices=%d emails=%d failed=%d",
		result.Day, result.Skipped, result.Birthdays, result.Anniversaries, result.Holidays, result.Notices, result.Emails, result.Failed)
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
