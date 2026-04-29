// ags-login is a minimal standalone binary that opens an interactive PTY
// session against an AGS sandbox instance.
//
// Unlike "ags instance login", this binary does NOT read any config file,
// does NOT call the control plane, and does NOT resolve the instance
// metadata. The caller is expected to provide the instance ID, the
// pre-acquired data plane access token, and the data plane domain
// information directly via flags or environment variables.
//
// Usage:
//
//	ags-login <instance-id> --region <region> --token <token> --domain <domain> [--user <user>]
//
// The effective data plane host used for the envd PTY RPC is:
//
//	49983-<instance-id>.<region>.<domain>
//
// Example:
//
//	ags-login sdi-xxxx \
//	    --region ap-chongqing \
//	    --domain tencentags.com \
//	    --token  sit__xxxxxxxx
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/TencentCloudAgentRuntime/ags-cli/internal/pty"
)

// Version information - set by ldflags at build time.
var (
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

const (
	defaultUser   = "user"
	defaultDomain = "tencentags.com"
	exeName       = "ags-login"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "%s: %v\n", exeName, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	var (
		region      string
		domain      string
		accessToken string
		user        string
		showVersion bool
	)

	fs := flag.NewFlagSet(exeName, flag.ContinueOnError)
	fs.StringVar(&region, "region", os.Getenv("AGS_REGION"), "Data plane region, e.g. ap-guangzhou (env: AGS_REGION)")
	fs.StringVar(&domain, "domain", envOrDefault("AGS_DOMAIN", defaultDomain), "Data plane base domain (env: AGS_DOMAIN)")
	fs.StringVar(&accessToken, "token", os.Getenv("AGS_ACCESS_TOKEN"), "Data plane access token. Leave empty if the instance has AuthMode=NONE (env: AGS_ACCESS_TOKEN)")
	fs.StringVar(&user, "user", envOrDefault("AGS_SANDBOX_USER", defaultUser), "User to run the shell as inside the sandbox (env: AGS_SANDBOX_USER)")
	fs.BoolVar(&showVersion, "version", false, "Print version information and exit")

	fs.Usage = func() {
		w := fs.Output()
		fmt.Fprintf(w, "%s — open an interactive PTY session to an AGS sandbox instance.\n\n", exeName)
		fmt.Fprintf(w, "Usage:\n  %s <instance-id> [flags]\n\nFlags:\n", exeName)
		fs.PrintDefaults()
		fmt.Fprintf(w, "\nExamples:\n")
		fmt.Fprintf(w, "  %s xxxx --region ap-chongqing --domain tencentags.com --token sit__xxxx\n", exeName)
		fmt.Fprintf(w, "  AGS_ACCESS_TOKEN=sit__xxxx %s xxxx --region ap-chongqing\n", exeName)
	}

	if err := fs.Parse(reorderArgs(fs, args)); err != nil {
		return err
	}

	if showVersion {
		fmt.Printf("%s version %s (commit %s, built %s)\n", exeName, Version, Commit, BuildTime)
		return nil
	}

	positional := fs.Args()
	if len(positional) < 1 {
		fs.Usage()
		return fmt.Errorf("missing required argument: <instance-id>")
	}
	if len(positional) > 1 {
		return fmt.Errorf("unexpected extra arguments: %v", positional[1:])
	}
	instanceID := strings.TrimSpace(positional[0])
	if instanceID == "" {
		return fmt.Errorf("instance-id must not be empty")
	}

	region = strings.TrimSpace(region)
	domain = strings.TrimSpace(domain)
	if region == "" {
		return fmt.Errorf("--region is required (or set AGS_REGION)")
	}
	// Fall back to the built-in default if the user (or AGS_DOMAIN) explicitly
	// passed an empty string. The flag's own default value already handles the
	// "flag not provided at all" case; this guard just makes --domain="" and
	// AGS_DOMAIN="" behave the same as omitting them.
	if domain == "" {
		domain = defaultDomain
	}

	// The data plane host uses the region-qualified domain, e.g.
	// "ap-chongqing.tencentags.com". Session.envdHost will further prepend
	// the envd port and instance ID to produce "49983-<id>.<region>.<domain>".
	dataPlaneDomain := fmt.Sprintf("%s.%s", region, domain)

	if user == "" {
		user = defaultUser
	}

	// NOTE: We intentionally do NOT listen for SIGINT here. Once Session.Connect
	// puts the local terminal into raw mode, Ctrl-C is transmitted to the remote
	// bash as the byte 0x03 rather than being delivered as a local signal, which
	// is the behavior users expect from an interactive login shell. We still
	// honor SIGTERM so that "kill <pid>" can tear the session down cleanly and
	// allow term.Restore (run via defer inside Session.Connect) to reset the
	// local tty state.
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()

	session := pty.NewSession(accessToken, dataPlaneDomain)
	if err := session.Connect(ctx, instanceID, user); err != nil {
		return fmt.Errorf("pty session failed: %w", err)
	}
	return nil
}

func envOrDefault(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

// reorderArgs groups all flag tokens (both "--flag value" and "--flag=value"
// forms) before any positional arguments so that the standard flag package —
// which otherwise stops parsing at the first non-flag token — still accepts
// the common CLI convention of putting positional args first, e.g.
//
//	ags-login <instance-id> --region r --token t
//
// Unknown flags are left where they are so that flag.Parse can emit its
// normal error, and a bare "--" separator preserves its usual meaning of
// "everything after this is positional".
func reorderArgs(fs *flag.FlagSet, args []string) []string {
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, len(args))

	for i := 0; i < len(args); i++ {
		a := args[i]

		// Explicit "--" separator: stop reordering, keep rest verbatim
		// as positional arguments (standard POSIX convention).
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}

		// Not a flag token → positional.
		if len(a) < 2 || a[0] != '-' {
			positional = append(positional, a)
			continue
		}

		// Normalize "--name" / "-name" → "name" and split off "=value" if any.
		name := strings.TrimLeft(a, "-")
		hasValue := false
		if idx := strings.IndexByte(name, '='); idx >= 0 {
			name = name[:idx]
			hasValue = true
		}

		flags = append(flags, a)

		// "--key=value" form already embeds the value; nothing to consume.
		if hasValue {
			continue
		}

		// Unknown flag: let flag.Parse surface the error naturally. We
		// conservatively do NOT consume the next token as its value.
		f := fs.Lookup(name)
		if f == nil {
			continue
		}

		// Boolean flags don't take a following value.
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}

		// Non-boolean flag expects the next token as its value.
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}

	return append(flags, positional...)
}
