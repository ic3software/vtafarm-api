package main

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/robfig/cron/v3"
	"k8s.io/client-go/tools/clientcmd"
)

const devContext = "rke2-vtafarm-dev"

func devClient() (*client, error) {
	raw, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return nil, err
	}
	// The active context may point at another cluster while the developer works.
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*raw, devContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, err
	}
	return newClient(cfg)
}

type devConfig struct {
	policy
	enabled, suspend bool
	schedule         cron.Schedule
}

func readDevConfig(lookup func(string) (string, bool)) (devConfig, error) {
	const prefix = "LONGHORN_BACKUP_CLEANUP_"
	get := func(key, fallback string) string {
		if value, ok := lookup(key); ok {
			return strings.TrimSpace(value)
		}
		return fallback
	}

	cfg := devConfig{enabled: true, policy: policy{dryRun: true}}
	cfg.job = get(prefix+"JOB", "longhorn-daily-backup")
	cfg.prefix = get("K8S_NAMESPACE_PREFIX", "fpp-user")
	if cfg.job == "" || cfg.prefix == "" {
		return cfg, fmt.Errorf("%sJOB and K8S_NAMESPACE_PREFIX must not be empty", prefix)
	}
	for key, field := range map[string]*bool{
		"ENABLED": &cfg.enabled, "DRY_RUN": &cfg.dryRun, "SUSPEND": &cfg.suspend,
	} {
		switch get(prefix+key, strconv.FormatBool(*field)) {
		case "true":
			*field = true
		case "false":
			*field = false
		default:
			return cfg, fmt.Errorf("%s%s must be true or false", prefix, key)
		}
	}
	var err error
	cfg.days, err = strconv.Atoi(get(prefix+"RETENTION_DAYS", "30"))
	if err != nil || cfg.days < 1 {
		return cfg, fmt.Errorf("%sRETENTION_DAYS must be a positive integer", prefix)
	}
	cfg.limit, err = strconv.Atoi(get(prefix+"MAX_DELETIONS", "10"))
	if err != nil || cfg.limit < 1 {
		return cfg, fmt.Errorf("%sMAX_DELETIONS must be a positive integer", prefix)
	}
	spec := get(prefix+"SCHEDULE", "0 4 * * *")
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	cfg.schedule, err = parser.Parse("CRON_TZ=UTC " + spec)
	if err != nil || cfg.schedule.Next(time.Now().UTC()).IsZero() {
		return cfg, fmt.Errorf("%sSCHEDULE must be a valid five-field UTC cron schedule", prefix)
	}
	return cfg, nil
}

func runDev() {
	if err := godotenv.Load(); err != nil && !os.IsNotExist(err) {
		log.Fatal("cannot load dev .env")
	}
	cfg, err := readDevConfig(os.LookupEnv)
	if err != nil {
		log.Fatal(err)
	}
	if !cfg.enabled || cfg.suspend {
		log.Printf("Dev backup cleanup inactive (enabled=%t suspend=%t)", cfg.enabled, cfg.suspend)
		return
	}
	log.Printf("Dev backup cleanup context=%s dryRun=%t retentionDays=%d maxDeletions=%d",
		devContext, cfg.dryRun, cfg.days, cfg.limit)
	for {
		c, err := devClient()
		if err == nil {
			err = c.run(cfg.policy, time.Now().UTC(), os.Stdout)
		}
		if err != nil {
			log.Printf("Dev backup cleanup failed: %v", err)
		}
		next := cfg.schedule.Next(time.Now().UTC())
		log.Printf("Next dev backup scan at %s", next.Format(time.RFC3339))
		time.Sleep(time.Until(next))
	}
}
