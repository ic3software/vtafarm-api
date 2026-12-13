package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/ic3software/vtafarm-api/internal/cloudflare"
	"github.com/ic3software/vtafarm-api/internal/config"
	"github.com/ic3software/vtafarm-api/internal/database"
	"github.com/ic3software/vtafarm-api/internal/didhosting"
	"github.com/ic3software/vtafarm-api/internal/ghcr"
	"github.com/ic3software/vtafarm-api/internal/internaldns"
	"github.com/ic3software/vtafarm-api/internal/k8s"
	"github.com/ic3software/vtafarm-api/internal/privatevta"
	"github.com/ic3software/vtafarm-api/internal/router"
	"github.com/ic3software/vtafarm-api/internal/setup"
	"github.com/ic3software/vtafarm-api/internal/upgrade"
	"github.com/ic3software/vtafarm-api/internal/vault"
)

func main() {
	_ = godotenv.Load()

	cfg := config.Load()

	if len(os.Args) > 1 && os.Args[1] == "migrate-private-vta" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := privatevta.Run(ctx, cfg, os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}

	db, err := database.Connect(cfg)
	if err != nil {
		log.Fatalf("database connect: %v", err)
	}

	if len(os.Args) == 2 && os.Args[1] == "preview-internal-dns" {
		client, err := k8s.NewClient(cfg)
		if err != nil {
			log.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		routes, err := internaldns.Preview(ctx, db, client, cfg.ClusterIngressIP)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("NAMESPACE\tSERVICE\tHOST\tROUTE")
		for _, route := range routes {
			fmt.Printf("%s\t%s\t%s\t%s\n", route.Namespace, route.Service, route.Host, route.Via)
		}
		return
	}

	if err := database.Migrate(cfg); err != nil {
		log.Fatalf("database migrate: %v", err)
	}

	// Full Stack provisioning and legacy DNS cleanup use Cloudflare.
	var cfClient *cloudflare.Client
	if cfg.Cloudflare.APIToken != "" && cfg.Cloudflare.ZoneID != "" {
		cfClient = cloudflare.New(cfg.Cloudflare.APIToken, cfg.Cloudflare.ZoneID)
	} else {
		log.Printf("warn: CLOUDFLARE_API_TOKEN or CLOUDFLARE_ZONE_ID not set — setup endpoints disabled")
	}

	// K8s client is optional; setup execution requires it.
	var k8sClient *k8s.Client
	if k8sCli, k8sErr := k8s.NewClient(cfg); k8sErr != nil {
		log.Printf("warn: K8s client unavailable: %v — vta setup execution disabled", k8sErr)
	} else {
		k8sClient = k8sCli
		log.Printf("K8s client initialised")
	}

	// A factory, not a client: which DID-hosting daemon to talk to is a property
	// of the session, so no URL is known here. Nothing is dialled at startup —
	// the shared daemon belongs to the platform stack, which on a first boot
	// does not exist yet.
	dhFactory := didhosting.NewFactory(cfg.DidHosting.Did, cfg.DidHosting.PrivateKey)
	if dhFactory != nil {
		log.Printf("DID hosting auto-upload enabled (client %s)", cfg.DidHosting.Did)
	} else {
		log.Printf("warn: DID_HOSTING_DID/PRIVATE_KEY not set — DID auto-upload disabled")
	}

	// Vault client provisions per-user secret isolation; setup requires it.
	var vaultClient *vault.Client
	if cfg.Vault.Addr != "" {
		vc, vErr := vault.New(vault.Config{
			Addr:         cfg.Vault.Addr,
			RoleID:       cfg.Vault.RoleID,
			SecretID:     cfg.Vault.SecretID,
			KVMount:      cfg.Vault.KVMount,
			K8sAuthMount: cfg.Vault.K8sAuthMount,
			AppRoleMount: cfg.Vault.AppRoleMount,
			SkipVerify:   cfg.Vault.SkipVerify,
		})
		if vErr != nil {
			log.Printf("warn: Vault client init failed: %v — vta setup disabled", vErr)
		} else {
			vaultClient = vc
			log.Printf("Vault client initialised (%s)", cfg.Vault.Addr)
		}
	} else {
		log.Printf("warn: VAULT_ADDR not set — vta setup disabled")
	}

	// Resuming assumes this process is the only one reading these rows — untrue
	// against the shared dev database. These recovery paths gate together; they
	// are the same hazard.
	if !cfg.OrchestratorResume {
		log.Printf("ORCHESTRATOR_RESUME=false — interrupted sessions, pools, and upgrades will not be re-attached")
	}

	workerCtx, stopWorkers := context.WithCancel(context.Background())
	defer stopWorkers()
	var orch *setup.Orchestrator
	if k8sClient != nil {
		go func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				ctx, cancel := context.WithTimeout(workerCtx, 45*time.Second)
				err := internaldns.Sync(ctx, db, k8sClient, cfg.ClusterIngressIP)
				cancel()
				if err != nil {
					log.Printf("internal DNS sync: %v", err)
				}
				select {
				case <-workerCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		orch = setup.NewOrchestrator(db, k8sClient, vaultClient, cfg.Vault.VTAAddr, dhFactory,
			cfg.ClusterIngressIP, cfg.ACMEClusterIssuer, cfg.VTAClaim.TrustTaskBase)
		if cfg.OrchestratorResume {
			orch.Resume(workerCtx)
			go orch.RunProvisionQueue(workerCtx)
			go orch.RunPoolPrewarmQueue(workerCtx)
		}
	}

	// Upgrade runner processes admin image-upgrade batches in the background;
	// like the orchestrator it re-attaches interrupted work on startup.
	var upgradeRunner *upgrade.Runner
	if k8sClient != nil {
		upgradeRunner = upgrade.NewRunner(db, k8sClient)
		if cfg.OrchestratorResume {
			upgradeRunner.Resume()
		}
	}

	// GHCR clients for listing available image tags (optional, one per component).
	var ghcrClient, mediatorGhcrClient, didsGhcrClient, vtcGhcrClient *ghcr.Client
	if cfg.GHCR.Owner != "" && cfg.GHCR.PackageName != "" {
		ghcrClient = ghcr.New(cfg.GHCR.Token, cfg.GHCR.Owner, cfg.GHCR.PackageName)
		log.Printf("GHCR image listing enabled for ghcr.io/%s/%s", cfg.GHCR.Owner, cfg.GHCR.PackageName)
	} else {
		log.Printf("warn: GITHUB_PACKAGE_OWNER or GITHUB_PACKAGE_NAME not set — vta image listing disabled")
	}
	if cfg.GHCR.Owner != "" && cfg.GHCR.MediatorPackageName != "" {
		mediatorGhcrClient = ghcr.New(cfg.GHCR.Token, cfg.GHCR.Owner, cfg.GHCR.MediatorPackageName)
		log.Printf("GHCR image listing enabled for ghcr.io/%s/%s", cfg.GHCR.Owner, cfg.GHCR.MediatorPackageName)
	} else {
		log.Printf("warn: GITHUB_PACKAGE_OWNER or GITHUB_MEDIATOR_PACKAGE_NAME not set — mediator image listing disabled")
	}
	if cfg.GHCR.Owner != "" && cfg.GHCR.DIDHostingDaemonPackageName != "" {
		didsGhcrClient = ghcr.New(cfg.GHCR.Token, cfg.GHCR.Owner, cfg.GHCR.DIDHostingDaemonPackageName)
		log.Printf("GHCR image listing enabled for ghcr.io/%s/%s", cfg.GHCR.Owner, cfg.GHCR.DIDHostingDaemonPackageName)
	} else {
		log.Printf("warn: GITHUB_PACKAGE_OWNER or GITHUB_DID_HOSTING_DAEMON_PACKAGE_NAME not set — dids image listing disabled")
	}
	if cfg.GHCR.Owner != "" && cfg.GHCR.VtcPackageName != "" {
		vtcGhcrClient = ghcr.New(cfg.GHCR.Token, cfg.GHCR.Owner, cfg.GHCR.VtcPackageName)
		log.Printf("GHCR image listing enabled for ghcr.io/%s/%s", cfg.GHCR.Owner, cfg.GHCR.VtcPackageName)
	} else {
		log.Printf("warn: GITHUB_PACKAGE_OWNER or GITHUB_VTC_PACKAGE_NAME not set — vtc image listing disabled")
	}

	r := router.Setup(workerCtx, db, cfClient, k8sClient, orch, upgradeRunner, ghcrClient, mediatorGhcrClient, didsGhcrClient, vtcGhcrClient, dhFactory, cfg)

	srv := &http.Server{
		Addr:    ":" + cfg.AppPort,
		Handler: r,
	}

	go func() {
		log.Printf("server listening on :%s (env=%s)", cfg.AppPort, cfg.AppEnv)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("shutting down server...")
	stopWorkers()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("server forced shutdown: %v", err)
	}
}
