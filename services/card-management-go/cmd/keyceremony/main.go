// keyceremony is a CLI tool for HSM key ceremony operations.
//
// Usage:
//
//	go run ./cmd/keyceremony -action=perform -tenant=platform -purpose=PIN_BLOCK -algorithm=AES-256 -n=3 -m=2
//	go run ./cmd/keyceremony -action=reconstruct -tenant=platform -ceremony-id=ceremony-xxx -shares-file=shares.json
//	go run ./cmd/keyceremony -action=audit -ceremony-id=ceremony-xxx
//	go run ./cmd/keyceremony -action=list-keys -tenant=platform
//	go run ./cmd/keyceremony -action=rotate -key-id=swk-xxx -tenant=platform
//	go run ./cmd/keyceremony -action=destroy -key-id=swk-xxx -tenant=platform
//
// Environment:
//	DATABASE_URL          - PostgreSQL connection string
//	HSM_PROVIDER          - "software" or "pkcs11" (default: software)
//	HSM_SOFTWARE_KEK      - base64-encoded AES-256 KEK for software provider
//	HSM_SOFTWARE_KEK_FILE - path to hex-encoded KEK file
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"card-management-go/hsm"
	_ "github.com/lib/pq"
)

func main() {
	var (
		action        = flag.String("action", "", "perform|reconstruct|audit|list-keys|rotate|destroy|health")
		tenant        = flag.String("tenant", "", "tenant ID")
		purpose       = flag.String("purpose", "PIN_BLOCK", "key purpose")
		algorithm     = flag.String("algorithm", "AES-256", "key algorithm")
		nCustodians   = flag.Int("n", 3, "number of custodians")
		mOfN          = flag.Int("m", 2, "minimum custodians for reconstruction")
		ceremonyID    = flag.String("ceremony-id", "", "ceremony ID for audit/reconstruct")
		keyID         = flag.String("key-id", "", "key ID for rotate/destroy")
		requestedBy   = flag.String("requested-by", os.Getenv("USER"), "requesting user")
		justification = flag.String("justification", "routine-key-ceremony", "business justification")
		sharesFile    = flag.String("shares-file", "", "JSON file with custodian shares for reconstruct")
	)
	flag.Parse()

	if *action == "" {
		flag.Usage()
		os.Exit(1)
	}

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL not set")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("DB open failed: %v", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		log.Fatalf("DB ping failed: %v", err)
	}

	providerName := os.Getenv("HSM_PROVIDER")
	if providerName == "" {
		providerName = "software"
	}
	cfg := map[string]string{
		"kek_env":     os.Getenv("HSM_SOFTWARE_KEK"),
		"kek_file":    os.Getenv("HSM_SOFTWARE_KEK_FILE"),
		"kek_version": os.Getenv("HSM_KEK_VERSION"),
	}
	provider, err := hsm.DefaultRegistry().Create(providerName, cfg)
	if err != nil {
		log.Fatalf("HSM provider init failed: %v", err)
	}
	defer provider.Close()

	ceremony := hsm.NewKeyCeremony(db, provider)
	if err := ceremony.InitSchema(); err != nil {
		log.Fatalf("Schema init failed: %v", err)
	}

	ctx := context.Background()

	switch *action {
	case "perform":
		if *tenant == "" {
			log.Fatal("-tenant required")
		}
		result, err := ceremony.PerformCeremony(ctx, hsm.CeremonyConfig{
			TenantID:      *tenant,
			Purpose:       *purpose,
			Algorithm:     *algorithm,
			NCustodians:   *nCustodians,
			MOfN:          *mOfN,
			RequestedBy:   *requestedBy,
			Justification: *justification,
		})
		if err != nil {
			log.Fatalf("Ceremony failed: %v", err)
		}
		fmt.Printf("Ceremony ID: %s\n", result.CeremonyID)
		fmt.Printf("Key ID:      %s\n", result.KeyID)
		fmt.Printf("Components:  %d\n", len(result.Components))
		fmt.Println("=== CUSTODIAN SHARES (PRINT ONCE — NEVER LOG OR STORE) ===")
		for _, c := range result.Components {
			fmt.Printf("  %s: %s (checksum: %s)\n", c.CustodianID, c.ShareHex, c.Checksum)
		}
		fmt.Println("=== END CUSTODIAN SHARES ===")

	case "reconstruct":
		if *tenant == "" || *ceremonyID == "" || *sharesFile == "" {
			log.Fatal("-tenant, -ceremony-id, and -shares-file required for reconstruct")
		}
		data, err := os.ReadFile(*sharesFile)
		if err != nil {
			log.Fatalf("Read shares file: %v", err)
		}
		var components []hsm.CustodianComponent
		if err := json.Unmarshal(data, &components); err != nil {
			log.Fatalf("Parse shares: %v", err)
		}
		keyID, err := ceremony.ReconstructKey(ctx, *ceremonyID, *tenant, components)
		if err != nil {
			log.Fatalf("Reconstruct failed: %v", err)
		}
		fmt.Printf("Reconstructed key handle: %s\n", keyID)

	case "audit":
		if *ceremonyID == "" {
			log.Fatal("-ceremony-id required")
		}
		auditLog, err := ceremony.AuditLog(ctx, *ceremonyID)
		if err != nil {
			log.Fatalf("Audit log failed: %v", err)
		}
		b, _ := json.MarshalIndent(auditLog, "", "  ")
		fmt.Println(string(b))

	case "list-keys":
		if *tenant == "" {
			log.Fatal("-tenant required")
		}
		keys, err := ceremony.ListActiveKeys(ctx, *tenant)
		if err != nil {
			log.Fatalf("List keys failed: %v", err)
		}
		b, _ := json.MarshalIndent(keys, "", "  ")
		fmt.Println(string(b))

	case "rotate":
		if *tenant == "" || *keyID == "" {
			log.Fatal("-tenant and -key-id required")
		}
		newKeyID, reencrypt, err := provider.RotateKey(ctx, *tenant, *keyID)
		if err != nil {
			log.Fatalf("Rotate failed: %v", err)
		}
		// In a real deployment this would iterate over all ciphertexts in PG
		// and re-encrypt them transactionally.
		_ = reencrypt
		if err := ceremony.MarkKeyDeprecated(ctx, *tenant, *keyID, *requestedBy); err != nil {
			log.Fatalf("Mark deprecated failed: %v", err)
		}
		fmt.Printf("Rotated %s -> %s\n", *keyID, newKeyID)

	case "destroy":
		if *tenant == "" || *keyID == "" {
			log.Fatal("-tenant and -key-id required")
		}
		if err := ceremony.MarkKeyDestroyed(ctx, *tenant, *keyID, *requestedBy); err != nil {
			log.Fatalf("Destroy failed: %v", err)
		}
		fmt.Printf("Destroyed key %s\n", *keyID)

	case "health":
		if err := provider.Health(ctx); err != nil {
			log.Fatalf("HSM health check failed: %v", err)
		}
		fmt.Println("HSM provider is healthy")

	default:
		log.Fatalf("Unknown action: %s", *action)
	}
}

var _ = time.Now
