package e2e

import (
	"flag"
	"os"
	"testing"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/store/pgtest"
)

// The gateway tests need Postgres (testcontainers or
// SPENDGATE_TEST_DATABASE_URL); without it they skip, unless
// SPENDGATE_REQUIRE_DB is set. The SDK-only tests in exact_test.go never touch
// the database.
//
// Each rapid check of TestGatewayRetriesProperty makes several paid requests
// against the chain: default to 15 checks instead of 100. -rapid.checks or
// RAPID_CHECKS override it.
func TestMain(m *testing.M) {
	flag.Parse()
	set := false
	flag.Visit(func(f *flag.Flag) { set = set || f.Name == "rapid.checks" })
	if _, env := os.LookupEnv("RAPID_CHECKS"); !env && !set {
		_ = flag.Set("rapid.checks", "15")
	}
	os.Exit(pgtest.Main(m))
}
