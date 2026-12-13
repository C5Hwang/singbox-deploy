package hubctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/C5Hwang/singbox-deploy/internal/deploy"
	"github.com/C5Hwang/singbox-deploy/internal/monitor"
	"github.com/C5Hwang/singbox-deploy/internal/relaylinks"
	"github.com/C5Hwang/singbox-deploy/internal/state"
)

// relayPublicationFile records the relay topology the published subscriptions
// currently describe. Republishing rewrites every group's files, so the marker
// is what keeps a periodic reconcile from doing that on every tick.
const relayPublicationFile = "relay_publication"

// RelayStanding is what the hub currently knows about each node's traffic, as
// the two questions a relay link asks of it: can this node still serve, and may
// it still carry other nodes' clients.
//
// The two differ by the relay traffic ratio. A node serves its own clients
// until its quota is spent, but it stops relaying once the fullest of its
// inbound, outbound and total usage reaches its ratio — a relay set to 80 hands
// its landing nodes back to their own addresses with a fifth of its allowance
// left for itself. At the default ratio of 100 the two questions have the same
// answer, which is how a relay behaved before the ratio existed.
//
// Anything the hub has no usage figures for counts as available, because the
// alternative is withdrawing a link that is working fine.
type RelayStanding struct {
	exhausted map[string]bool
	capped    map[string]bool
	ratios    relaylinks.TrafficRatios
}

// Serving reports whether a node still has traffic to spend at all. A node
// that has none has had its sing-box stopped by its own monitor, so as a
// landing node it is off the air and as a relay it has withdrawn its rules.
func (s RelayStanding) Serving(nodeID string) bool {
	return !s.exhausted[standingKey(nodeID)]
}

// Relaying reports whether a node may carry other nodes' clients: it still has
// traffic to spend, and it has not reached its relay traffic ratio.
func (s RelayStanding) Relaying(nodeID string) bool {
	key := standingKey(nodeID)
	return !s.exhausted[key] && !s.capped[key]
}

// Capped reports whether a node has reached its relay traffic ratio while it
// still has quota left. Unlike a node that is out of quota it is still up and
// has no reason of its own to stop forwarding, so the hub has to tell it to.
func (s RelayStanding) Capped(nodeID string) bool {
	key := standingKey(nodeID)
	return s.capped[key] && !s.exhausted[key]
}

// TrafficRatio returns the relay traffic ratio that applies to a node.
func (s RelayStanding) TrafficRatio(nodeID string) int {
	return s.ratios.For(nodeID)
}

// Standing reports whether a link can forward: its relay may carry traffic and
// its landing node is there to receive it.
func (s RelayStanding) Standing(link relaylinks.Link) bool {
	return s.Relaying(link.RelayID) && s.Serving(link.LandingID)
}

func standingKey(nodeID string) string {
	return strings.ToLower(strings.TrimSpace(nodeID))
}

// RelayStanding reads every node's standing from the spoke snapshot the monitor
// refresh keeps, the hub's own monitor database, and the ratio registry.
func (c *Controller) RelayStanding() (RelayStanding, error) {
	c.defaults()
	ratios, err := relaylinks.LoadTrafficRatios(c.Layout)
	if err != nil {
		return RelayStanding{}, fmt.Errorf("load relay traffic ratios: %w", err)
	}
	standing := RelayStanding{
		exhausted: make(map[string]bool, 8),
		capped:    make(map[string]bool, 8),
		ratios:    ratios,
	}
	sources, err := monitor.ReadRemoteSources(deploy.RemoteMonitorPath(c.Layout))
	if err != nil {
		return RelayStanding{}, fmt.Errorf("read spoke monitor snapshot: %w", err)
	}
	for _, source := range sources {
		if source.ID == "" {
			continue
		}
		key := standingKey(source.ID)
		standing.exhausted[key] = sourceQuotaExhausted(source)
		standing.capped[key] = sourceRatioReached(source, ratios.For(key))
	}
	if localCfg, err := deploy.LoadProtocolConfig(c.Layout); err == nil && localCfg.DeployMonitor {
		exhausted, capped := c.hubQuotaStanding(localCfg, ratios.For(relaylinks.HubNodeID))
		standing.exhausted[relaylinks.HubNodeID] = exhausted
		standing.capped[relaylinks.HubNodeID] = capped
	}
	return standing, nil
}

// sourceQuotaExhausted reads one spoke's summary. Each direction is checked
// separately because a node can exhaust its inbound allowance while its total
// still has room.
func sourceQuotaExhausted(source monitor.SourceSummary) bool {
	return (source.InLimitBytes > 0 && source.InRemainingBytes == 0) ||
		(source.OutLimitBytes > 0 && source.OutRemainingBytes == 0) ||
		(source.TotalLimitBytes > 0 && source.TotalRemainingBytes == 0)
}

// sourceRatioReached reports whether the fullest of a spoke's quotas has
// reached percent of its limit. The limits in a summary already include the
// cycle's traffic package, so granting one lowers the share used and brings a
// capped relay back without anything here knowing packages exist.
func sourceRatioReached(source monitor.SourceSummary, percent int) bool {
	return ratioReached(source.InUsedBytes, source.InLimitBytes, percent) ||
		ratioReached(source.OutUsedBytes, source.OutLimitBytes, percent) ||
		ratioReached(source.TotalUsedBytes, source.TotalLimitBytes, percent)
}

// ratioReached reports whether used is at least percent of limit. A direction
// with no limit has no share to reach. The products are compared at 128 bits:
// a quota is a byte count, and a large one times 100 does not fit in 64.
func ratioReached(used, limit uint64, percent int) bool {
	if limit == 0 || percent <= 0 {
		return false
	}
	usedHi, usedLo := bits.Mul64(used, 100)
	limitHi, limitLo := bits.Mul64(limit, uint64(percent))
	return usedHi > limitHi || (usedHi == limitHi && usedLo >= limitLo)
}

// hubQuotaStanding answers the same two questions for the hub, whose usage is
// in its own monitor database rather than in the spoke snapshot. A database
// that cannot be read reports neither: an unreadable counter is not evidence
// that the allowance is gone.
func (c *Controller) hubQuotaStanding(cfg deploy.Config, percent int) (exhausted, capped bool) {
	limits := monitor.TrafficLimits{
		InBytes:    cfg.TrafficInLimitBytes,
		OutBytes:   cfg.TrafficOutLimitBytes,
		TotalBytes: cfg.TrafficTotalLimitBytes,
	}
	if limits == (monitor.TrafficLimits{}) {
		return false, false
	}
	now := time.Now().UTC()
	used, err := monitor.CurrentTrafficTotals(c.Layout, cfg.ResetDay, cfg.ResetHour, now)
	if err != nil {
		return false, false
	}
	pkg, err := monitor.CurrentTrafficPackage(c.Layout, cfg.ResetDay, cfg.ResetHour, now)
	if err != nil {
		return false, false
	}
	limits = limits.WithPackage(pkg)
	capped = ratioReached(used.InBytes, limits.InBytes, percent) ||
		ratioReached(used.OutBytes, limits.OutBytes, percent) ||
		ratioReached(used.Total(), limits.TotalBytes, percent)
	return limits.Exceeded(used), capped
}

// ReconcileRelayPublication converges the fleet on the relay topology the
// registries currently describe. It republishes the subscriptions and reinstalls
// the affected rulesets whenever that topology has moved — a relay crossed its
// quota or its relay traffic ratio, got its allowance back at a cycle reset or
// from a traffic package, or a landing node's ports or address were edited out
// from under the relay fronting it. A client recovers by refetching alone,
// because only the address inside each node changes.
//
// It is called on the hub monitor's refresh timer, so the comparison against the
// last converged state is what keeps it from rewriting every group's files and
// re-pushing every ruleset on every tick.
func (c *Controller) ReconcileRelayPublication(ctx context.Context) error {
	c.defaults()
	desired, relays, err := c.relayPublicationState()
	if err != nil {
		return err
	}
	previous, err := c.readRelayPublication()
	if err != nil {
		return err
	}
	if desired == previous {
		return nil
	}
	var errs []error
	// The rulesets are installed before the addresses are published, so a
	// client is never handed a relay that is not forwarding yet.
	for _, relayID := range relays {
		if err := c.ApplyRelayFor(ctx, relayID, io.Discard); err != nil {
			errs = append(errs, fmt.Errorf("reinstall relay forwarding on %s: %w", relayID, err))
		}
	}
	if err := c.RefreshSubscriptions(ctx); err != nil {
		errs = append(errs, fmt.Errorf("republish subscriptions after a relay change: %w", err))
	}
	if len(errs) > 0 {
		// The marker is left untouched so the next tick retries rather than
		// treating a half-converged fleet as the state clients are served.
		return errors.Join(errs...)
	}
	return c.writeRelayPublication(desired)
}

// relayPublicationState renders the topology the next convergence would produce
// — one line per fronted node naming the relay actually carrying it and the
// exact ports it forwards, or "direct" when no relay is — together with every
// relay that would have to be reinstalled to get there.
//
// The ports are part of the line because they are what drifts silently: editing
// a landing node's protocols moves the port its relay has to send to, and
// nothing else about the topology changes to say so.
//
// A relay that is out of quota is deliberately left out of the reinstall list.
// Its own monitor has already withdrawn its rules, and reinstalling them here
// would put an exhausted relay straight back to carrying other nodes' traffic
// for the rest of the cycle. It rejoins the list when its allowance returns.
//
// A relay that has only reached its relay traffic ratio is the opposite case.
// It is still serving its own clients, so nothing on the node has withdrawn
// anything, and the reinstall — which hands it an empty job — is what stops it
// forwarding. Its landing nodes' lines say so, which keeps "stood down by the
// ratio" a different state from "stood down because the relay is out of quota":
// a relay that leaves the second for the first, by being granted a package that
// is not enough to bring it under its ratio, has just had its rules restored by
// its own monitor and needs them withdrawn again.
func (c *Controller) relayPublicationState() (string, []string, error) {
	links, err := relaylinks.Load(c.Layout)
	if err != nil {
		return "", nil, fmt.Errorf("load relay links: %w", err)
	}
	if len(links) == 0 {
		return "", nil, nil
	}
	endpoints, err := c.RelayEndpoints()
	if err != nil {
		return "", nil, err
	}
	standing, err := c.RelayStanding()
	if err != nil {
		return "", nil, err
	}
	rewrites := RelayRewrites(links, endpoints, standing.Standing)

	lines := make([]string, 0, len(links))
	relays := make([]string, 0, len(links))
	seen := make(map[string]struct{}, len(links))
	for _, link := range links {
		if _, duplicate := seen[link.RelayID]; !duplicate {
			seen[link.RelayID] = struct{}{}
			if standing.Serving(link.RelayID) {
				relays = append(relays, link.RelayID)
			}
		}
		rewrite, fronted := rewrites[link.LandingID]
		if !fronted {
			line := link.LandingID + "=direct"
			if standing.Capped(link.RelayID) {
				line += "|" + link.RelayID + " at its relay traffic ratio"
			}
			lines = append(lines, line)
			continue
		}
		mappings := make([]string, 0, len(rewrite.Ports))
		for target, relayPort := range rewrite.Ports {
			mappings = append(mappings, fmt.Sprintf("%d>%d", relayPort, target))
		}
		sort.Strings(mappings)
		lines = append(lines, link.LandingID+"="+link.RelayID+"|"+rewrite.To+"|"+strings.Join(mappings, ","))
	}
	sort.Strings(lines)
	sort.Strings(relays)
	return strings.Join(lines, "\n"), relays, nil
}

func (c *Controller) relayPublicationPath() string {
	return filepath.Join(c.Layout.StateDir, relayPublicationFile)
}

func (c *Controller) readRelayPublication() (string, error) {
	raw, err := os.ReadFile(c.relayPublicationPath())
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read relay publication marker: %w", err)
	}
	return strings.TrimRight(string(raw), "\n"), nil
}

func (c *Controller) writeRelayPublication(value string) error {
	path := c.relayPublicationPath()
	if value == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("clear relay publication marker: %w", err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create state directory for the relay publication marker: %w", err)
	}
	return state.WriteFileAtomic(path, []byte(value+"\n"), 0o600)
}
