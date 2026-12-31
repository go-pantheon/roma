package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/go-pantheon/roma/pkg/startup"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "topologycheck: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: topologycheck <generate|validate|validate-bundle> [flags|path|-]")
	}
	switch args[0] {
	case "generate":
		return runGenerate(args[1:], stdout)
	case "validate":
		return runValidate(args[1:], stdin, stdout)
	case "validate-bundle":
		return runValidateBundle(args[1:], stdin, stdout)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func runGenerate(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	profile := fs.String("profile", "DEV", "deployment profile")
	color := fs.String("color", "local", "deployment color")
	zone := fs.Uint("zone", 0, "optional zone id")
	sidsRaw := fs.String("sids", "1", "comma-separated logical server IDs")
	gates := fs.Int("gates", 0, "number of gate instances (default: len(sids))")
	transportsRaw := fs.String("transports", "tcp,ws,kcp", "comma-separated transports")
	guild := fs.Bool("guild", true, "enable guild")
	guildV2 := fs.Bool("guild-v2", true, "enable guild v2")
	paymentDelivery := fs.Bool("payment-delivery", false, "enable automatic payment delivery")
	timers := fs.Bool("timers", true, "enable persistent player timers")
	broadcast := fs.String("broadcast", startup.BroadcastModeDiscovery, "broadcast mode (discovery|static|redis)")
	maxGates := fs.Int("max-gates", startup.DefaultBroadcastMaxGates, "max broadcast gates")
	baseHost := fs.String("base-host", "127.0.0.1", "base IPv4 host")
	basePort := fs.Uint("base-port", 18000, "starting TCP/UDP port")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sids, err := parseSIDs(*sidsRaw)
	if err != nil {
		return err
	}
	transports := splitNonEmpty(*transportsRaw)
	spec, err := startup.DefaultTopology(startup.TopologyOptions{
		Profile:           *profile,
		Color:             *color,
		Zone:              uint32(*zone),
		SIDs:              sids,
		GateCount:         *gates,
		Transports:        transports,
		GuildEnabled:      *guild,
		GuildV2Enabled:    *guildV2,
		PaymentDelivery:   *paymentDelivery,
		TimersEnabled:     *timers,
		BroadcastMode:     *broadcast,
		BroadcastMaxGates: *maxGates,
		BaseHost:          *baseHost,
		BasePort:          uint16(*basePort),
	})
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	if err := startup.ValidateRedacted(raw, nil); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", raw)
	return err
}

func runValidate(args []string, stdin io.Reader, stdout io.Writer) error {
	raw, err := readInput(args, stdin)
	if err != nil {
		return err
	}
	if err := startup.ValidateRedacted(raw, nil); err != nil {
		return err
	}
	var spec startup.TopologySpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("decode topology json: %w", err)
	}
	if err := startup.ValidateTopology(&spec); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "TOPOLOGY_OK")
	return err
}

func runValidateBundle(args []string, stdin io.Reader, stdout io.Writer) error {
	raw, err := readInput(args, stdin)
	if err != nil {
		return err
	}
	if err := startup.ValidateConfigBundleJSON(raw); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "BUNDLE_GO_OK")
	return err
}

func readInput(args []string, stdin io.Reader) ([]byte, error) {
	if len(args) != 1 {
		return nil, errors.New("expected exactly one input path or '-'")
	}
	if args[0] == "-" {
		return io.ReadAll(io.LimitReader(stdin, 4<<20))
	}
	return os.ReadFile(args[0]) //nolint:gosec // CLI intentionally reads user-supplied config path
}

func parseSIDs(raw string) ([]int64, error) {
	parts := splitNonEmpty(raw)
	if len(parts) == 0 {
		return nil, errors.New("sids must not be empty")
	}
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		id, err := strconv.ParseInt(p, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid sid %q", p)
		}
		out = append(out, id)
	}
	return out, nil
}

func splitNonEmpty(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
