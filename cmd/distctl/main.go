// Command distctl is the operator CLI: validate, explain, sync-status, restore.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/drycc/distribution/internal/config"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	case "explain":
		return runExplain(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		printf(stderr, "distctl: unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
}

// printf and println discard the write error: the process exit code is the
// only channel an operator reads.
func printf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func println(w io.Writer, args ...any) {
	_, _ = fmt.Fprintln(w, args...)
}

func usage(w io.Writer) {
	println(w, "usage:")
	println(w, "  distctl validate <routing.yaml|sync.yaml>")
	println(w, "  distctl explain [-config <routing.yaml>] <ip> <repository>")
}

func runValidate(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		println(stderr, "usage: distctl validate <routing.yaml|sync.yaml>")
		return 2
	}
	path := args[0]
	data, err := os.ReadFile(path)
	if err != nil {
		printf(stderr, "distctl: %v\n", err)
		return 1
	}
	if isSyncConfig(data) {
		s, err := config.ParseSync(data)
		if err != nil {
			printf(stderr, "%s: %v\n", path, err)
			return 1
		}
		printf(stdout, "%s: ok (sync, %d targets)\n", path, len(s.Targets))
		return 0
	}
	r, err := config.ParseRouting(data)
	if err != nil {
		printf(stderr, "%s: %v\n", path, err)
		return 1
	}
	defer func() { _ = r.Close() }()
	printf(stdout, "%s: ok (routing, %d rules, %d groups, %d mirrors)\n",
		path, len(r.Rules), len(r.Groups), len(r.Mirrors))
	return 0
}

// isSyncConfig distinguishes the two file kinds by their top-level keys.
func isSyncConfig(data []byte) bool {
	var top map[string]yaml.Node
	if err := yaml.Unmarshal(data, &top); err != nil {
		return false
	}
	_, ok := top["targets"]
	return ok
}

func runExplain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", defaultRoutingConfig(), "path to routing.yaml")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		println(stderr, "usage: distctl explain [-config <routing.yaml>] <ip> <repository>")
		return 2
	}
	ip, err := netip.ParseAddr(fs.Arg(0))
	if err != nil {
		printf(stderr, "distctl: invalid client address %q: %v\n", fs.Arg(0), err)
		return 1
	}
	repo := fs.Arg(1)

	r, err := config.LoadRouting(*path)
	if err != nil {
		printf(stderr, "distctl: %v\n", err)
		return 1
	}
	defer func() { _ = r.Close() }()

	country, _, countryOK := r.Country(ip)
	asn, asnOK := r.ASN(ip)
	group, ruleID := r.Match(context.Background(), ip, repo)

	members := []string{"origin"}
	selected := "origin"
	if group != "origin" {
		ordered := r.Members(group, ip.String())
		members = members[:0]
		for _, m := range ordered {
			members = append(members, m.Name)
		}
		members = append(members, "origin")
		selected = members[0]
		if len(ordered) == 0 {
			selected = "origin"
		}
	}

	printf(stdout, "client: %s\n", ip)
	printf(stdout, "country: %s\n", orUnknown(country, countryOK))
	printf(stdout, "asn: %s\n", orUnknownASN(asn, asnOK))
	printf(stdout, "repository: %s\n", repo)
	printf(stdout, "rule: %s\n", ruleID)
	printf(stdout, "group: %s\n", group)
	printf(stdout, "members: %s\n", strings.Join(members, ", "))
	printf(stdout, "selected: %s\n", selected)
	return 0
}

func defaultRoutingConfig() string {
	if p := os.Getenv("ROUTING_CONFIG"); p != "" {
		return p
	}
	return "configs/routing.yaml"
}

func orUnknown(v string, ok bool) string {
	if !ok || v == "" {
		return "unknown"
	}
	return v
}

func orUnknownASN(v uint32, ok bool) string {
	if !ok || v == 0 {
		return "unknown"
	}
	return fmt.Sprint(v)
}
