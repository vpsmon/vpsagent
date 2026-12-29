package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	assets "github.com/vpsmon/vpsagent"
	"github.com/vpsmon/vpsagent/internal/update"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/vpsmon/vpsagent/internal/apphelper"
	"github.com/vpsmon/vpsagent/internal/cloud"
	"github.com/vpsmon/vpsagent/internal/service"
	"github.com/vpsmon/vpsmonlib/metrics"
)

// snapshotSetting reads VPSAGENT_INCIDENT_SNAPSHOTS. Unrecognized values
// disable captures rather than guess.
func snapshotSetting(value string) (enabled, followCloud bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return false, true
	case "1", "true", "yes", "on":
		return true, false
	default:
		return false, false
	}
}

func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "recover-update" && os.Args[2] == "--boot" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := update.RecoverAtBoot(ctx); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "print-helper" {
		switch os.Args[2] {
		case "update", "remove":
			data, err := assets.Files.ReadFile("scripts/" + os.Args[2] + ".sh")
			if err != nil {
				log.Fatal(err)
			}
			if _, err := os.Stdout.Write(data); err != nil {
				log.Fatal(err)
			}
			return
		default:
			log.Fatal("unknown helper")
		}
	}
	if len(os.Args) == 2 && os.Args[1] == "apps-helper" {
		if err := runAppsHelper(); err != nil {
			log.Fatalf("vpsagent apps: %v", err)
		}
		return
	}
	if len(os.Args) == 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		var err error
		switch os.Args[1] {
		case "version":
			fmt.Println(update.Version)
			return
		case "capabilities":
			fmt.Println("systemd-notify-v1")
			return
		case "enable-remote-updates":
			err = update.Enable(ctx)
		case "disable-remote-updates":
			err = update.Disable(ctx)
		case "enable-apps":
			err = update.EnableApps(ctx)
		case "disable-apps":
			err = update.DisableApps(ctx)
		case "update":
			err = update.UpdateLatest(ctx)
		case "apply-update":
			err = update.ApplyPending(ctx)
		default:
			goto normal
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
normal:
	if len(os.Args) > 1 && os.Args[1] == "connect" {
		connect(os.Args[2:])
		return
	}
	if len(os.Args) > 1 {
		log.Fatalf("unknown command %q; use 'vpsagent connect' or run without arguments", os.Args[1])
	}

	cloudURL := os.Getenv("VPSAGENT_CLOUD_URL")
	cloudToken := os.Getenv("VPSAGENT_CLOUD_TOKEN")
	if path := os.Getenv("VPSAGENT_CONFIG"); path != "" {
		credentials, err := cloud.LoadCredentials(path)
		if err != nil {
			log.Fatalf("load VPSAGENT_CONFIG: %v", err)
		}
		cloudURL, cloudToken = credentials.URL, credentials.Token
	}
	// Unset follows the Cloud workspace setting; true or false on the server
	// takes precedence.
	snapshots, followCloud := snapshotSetting(os.Getenv("VPSAGENT_INCIDENT_SNAPSHOTS"))
	client, err := cloud.New(cloud.Config{
		URL: cloudURL, Token: cloudToken,
		AllowInsecure:       envBool("VPSAGENT_ALLOW_INSECURE"),
		EnableSnapshots:     snapshots,
		FollowCloudCaptures: followCloud,
	})
	if err != nil {
		log.Fatalf("invalid Cloud configuration: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client.StartControl(ctx, update.Version)
	client.StartApps(ctx)
	// Incident captures measure processes on demand at a threshold crossing,
	// so the periodic collector does not scan them.
	metrics.StartCollectorWithOptions(metrics.Options{Containers: snapshots})
	log.Printf("vpsagent %s collecting local metrics and uploading to %s", update.Version, cloudURL)
	client.Start(ctx)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-client.Ready():
			if err := service.NotifyReady(); err != nil {
				log.Printf("vpsagent: unable to report service readiness: %v", err)
			}
		}
	}()
	<-ctx.Done()
}

// runAppsHelper is the main process of vpsagent-apps.service.
func runAppsHelper() error {
	if os.Getenv("NOTIFY_SOCKET") == "" {
		return errors.New("systemd starts this; turn it on with 'sudo vpsagent enable-apps'")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if executable, err := os.Executable(); err == nil {
		go func() {
			apphelper.WaitUntilReplaced(ctx, "/proc/self/exe", executable, 5*time.Second)
			cancel()
		}()
	}
	return apphelper.New().Run(ctx, apphelper.SocketPath, func() {
		if err := service.Notify("READY=1\nSTATUS=Reading containers and services"); err != nil {
			log.Printf("vpsagent apps: unable to report readiness: %v", err)
		}
	})
}

func connect(args []string) {
	flags := flag.NewFlagSet("vpsagent connect", flag.ExitOnError)
	url := flags.String("url", "", "VPSmon Cloud HTTPS URL")
	setupToken := flags.String("setup-token", "", "short-lived token from VPSmon Cloud")
	setupTokenStdin := flags.Bool("setup-token-stdin", false, "read the setup token from standard input")
	configPath := flags.String("config", "", "owner-only credentials file to create")
	allowInsecure := flags.Bool("allow-insecure-local", false, "allow HTTP only for a localhost development Cloud")
	_ = flags.Parse(args)
	if *configPath == "" {
		fmt.Fprintln(os.Stderr, "--config is required; for a service install use /opt/vpsagent/cloud.json")
		os.Exit(2)
	}
	token := *setupToken
	if *setupTokenStdin {
		if token != "" {
			log.Fatal("use either --setup-token or --setup-token-stdin")
		}
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 4097))
		if err != nil || len(data) > 4096 {
			log.Fatal("unable to read setup token from standard input")
		}
		token = strings.TrimSpace(string(data))
	}
	if err := cloud.Connect(context.Background(), *url, token, *configPath, *allowInsecure); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Cloud connected. Set VPSAGENT_CONFIG=%s and start vpsagent.\n", *configPath)
}
