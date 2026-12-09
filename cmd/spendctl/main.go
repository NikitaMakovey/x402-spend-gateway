// Command spendctl is the operator CLI of the spend gateway. It talks to the
// admin API (ADMIN_ADDR of `spendgate serve`) with an admin key created by
// `spendgate admin-key-create`.
//
//	spendctl agent create -name N [-wallet 0x...]
//	spendctl agent rotate-key -id AGENT
//	spendctl policy set -agent AGENT -file rules.json   (-file - reads stdin)
//	spendctl policy get -agent AGENT
//	spendctl policy history -agent AGENT
//	spendctl budget -agent AGENT [-date YYYY-MM-DD]
//	spendctl channels -agent AGENT
//	spendctl mandates list [-status pending] [-agent AGENT]
//	spendctl mandates get -id MANDATE
//	spendctl mandates approve -id MANDATE [-note TEXT]
//	spendctl mandates reject -id MANDATE [-note TEXT]
//
// A mandate shows what the paid request does (method, request hash, the start
// of the body) next to its price. A rejection's note is returned to the agent.
//
// Global flags (before the command): -addr (SPENDCTL_ADDR, default
// http://127.0.0.1:8081) and -key-file (SPENDCTL_ADMIN_KEY_FILE). The key can
// also come from SPENDCTL_ADMIN_KEY. Output is JSON.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/NikitaMakovey/x402-spend-gateway/internal/admin"
	"github.com/NikitaMakovey/x402-spend-gateway/internal/policy"
)

// DefaultAddr is the default admin listener.
const DefaultAddr = "http://127.0.0.1:8081"

const usage = `usage: spendctl [-addr URL] [-key-file FILE] <command>

commands:
  agent create -name N [-wallet 0x...]
  agent rotate-key -id AGENT
  policy set -agent AGENT -file rules.json   (-file - reads stdin)
  policy get -agent AGENT
  policy history -agent AGENT
  budget -agent AGENT [-date YYYY-MM-DD]
  channels -agent AGENT
  mandates list [-status pending|approved|rejected|expired|superseded] [-agent AGENT]
  mandates get -id MANDATE
  mandates approve -id MANDATE [-note TEXT]
  mandates reject -id MANDATE [-note TEXT]   (the note is shown to the agent)

environment: SPENDCTL_ADDR, SPENDCTL_ADMIN_KEY_FILE, SPENDCTL_ADMIN_KEY`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "spendctl:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout io.Writer) error {
	global := flag.NewFlagSet("spendctl", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	addr := global.String("addr", or(getenv("SPENDCTL_ADDR"), DefaultAddr), "admin API base URL")
	keyFile := global.String("key-file", getenv("SPENDCTL_ADMIN_KEY_FILE"), "file holding the admin key")
	if err := global.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	args = global.Args()
	if len(args) == 0 {
		return errors.New(usage)
	}
	key, err := adminKey(*keyFile, getenv)
	if err != nil {
		return err
	}
	c := &admin.Client{BaseURL: *addr, Key: key}

	cmd := args[0]
	if cmd == "agent" || cmd == "policy" || cmd == "mandates" {
		if len(args) < 2 {
			return errors.New(usage)
		}
		cmd, args = cmd+" "+args[1], args[2:]
	} else {
		args = args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		name   = fs.String("name", "", "agent name")
		wallet = fs.String("wallet", "", "agent wallet (default: the gateway's signing key)")
		id     = fs.String("id", "", "agent or mandate id")
		agent  = fs.String("agent", "", "agent id")
		file   = fs.String("file", "", "policy JSON file (- for stdin)")
		date   = fs.String("date", "", "UTC day, YYYY-MM-DD (default today)")
		status = fs.String("status", "", "mandate status filter")
		note   = fs.String("note", "", "decision note (a rejection's note is shown to the agent)")
	)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected arguments %q", cmd, fs.Args())
	}

	var out any
	switch cmd {
	case "agent create":
		if *name == "" {
			return errors.New("agent create: -name is required")
		}
		out, err = c.CreateAgent(ctx, *name, *wallet)
	case "agent rotate-key":
		var u uuid.UUID
		if u, err = parseID("-id", *id); err == nil {
			out, err = c.RotateKey(ctx, u)
		}
	case "policy set":
		var u uuid.UUID
		if u, err = parseID("-agent", *agent); err != nil {
			return err
		}
		raw, err := readPolicy(*file, stdin)
		if err != nil {
			return err
		}
		out, err = c.PutPolicy(ctx, u, raw)
		if err != nil {
			return err
		}
	case "policy get":
		var u uuid.UUID
		if u, err = parseID("-agent", *agent); err == nil {
			out, err = c.Policy(ctx, u)
		}
	case "policy history":
		var u uuid.UUID
		if u, err = parseID("-agent", *agent); err == nil {
			var vs []policy.Version
			vs, err = c.PolicyHistory(ctx, u)
			out = admin.PolicyHistory{Versions: vs}
		}
	case "budget":
		var u uuid.UUID
		if u, err = parseID("-agent", *agent); err != nil {
			return err
		}
		var day time.Time
		if *date != "" {
			if day, err = time.Parse(time.DateOnly, *date); err != nil {
				return errors.New("budget: -date must be YYYY-MM-DD")
			}
		}
		out, err = c.Budget(ctx, u, day)
	case "channels":
		var u uuid.UUID
		if u, err = parseID("-agent", *agent); err == nil {
			out, err = c.Channels(ctx, u)
		}
	case "mandates list":
		var u uuid.UUID
		if *agent != "" {
			if u, err = parseID("-agent", *agent); err != nil {
				return err
			}
		}
		var list []admin.MandateView
		list, err = c.Mandates(ctx, *status, u)
		out = admin.MandateList{Mandates: list}
	case "mandates get":
		var u uuid.UUID
		if u, err = parseID("-id", *id); err == nil {
			out, err = c.Mandate(ctx, u)
		}
	case "mandates approve", "mandates reject":
		var u uuid.UUID
		if u, err = parseID("-id", *id); err != nil {
			return err
		}
		if cmd == "mandates approve" {
			out, err = c.Approve(ctx, u, *note)
		} else {
			out, err = c.Reject(ctx, u, *note)
		}
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func adminKey(file string, getenv func(string) string) (string, error) {
	if file != "" {
		raw, err := os.ReadFile(file) // #nosec G304 -- the operator names the key file
		if err != nil {
			return "", fmt.Errorf("read admin key file: %w", err)
		}
		if k := strings.TrimSpace(string(raw)); k != "" {
			return k, nil
		}
		return "", errors.New("admin key file is empty")
	}
	if k := strings.TrimSpace(getenv("SPENDCTL_ADMIN_KEY")); k != "" {
		return k, nil
	}
	return "", errors.New("no admin key: set -key-file, SPENDCTL_ADMIN_KEY_FILE or SPENDCTL_ADMIN_KEY")
}

func readPolicy(file string, stdin io.Reader) (json.RawMessage, error) {
	if file == "" {
		return nil, errors.New("policy set: -file is required")
	}
	var (
		raw []byte
		err error
	)
	if file == "-" {
		raw, err = io.ReadAll(io.LimitReader(stdin, admin.MaxBodyBytes+1))
	} else {
		raw, err = os.ReadFile(file) // #nosec G304 -- the operator names the policy file
	}
	if err != nil {
		return nil, fmt.Errorf("policy set: %w", err)
	}
	if !json.Valid(raw) {
		return nil, errors.New("policy set: the file is not valid JSON")
	}
	return raw, nil
}

func parseID(flagName, v string) (uuid.UUID, error) {
	if v == "" {
		return uuid.Nil, fmt.Errorf("%s is required", flagName)
	}
	u, err := uuid.Parse(v)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%s: not a UUID", flagName)
	}
	return u, nil
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
