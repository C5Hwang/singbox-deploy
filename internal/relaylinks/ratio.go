package relaylinks

import (
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/C5Hwang/singbox-deploy/internal/paths"
	"github.com/C5Hwang/singbox-deploy/internal/state"
)

const (
	ratiosDir = "relay_traffic_ratios"

	// DefaultTrafficRatio is the relay traffic ratio of a node nothing was ever
	// recorded for. At 100 a relay keeps forwarding until its quota is spent,
	// which is exactly what a relay did before the ratio existed, so an
	// installation upgraded from that version behaves as it always has without
	// anything having to be written for it.
	DefaultTrafficRatio = 100

	// MinTrafficRatio is the lowest ratio that can be set. A relay that may
	// spend none of its traffic relaying is not a relay; removing its links is
	// how that is said.
	MinTrafficRatio = 1
)

// TrafficRatios holds, per node ID, the share of its traffic quota a node may
// use up before it stops relaying for others. The share is measured the way the
// dashboard measures a quota: the fullest of inbound, outbound and total usage
// against the limit in force, traffic package included.
//
// Only ratios that differ from the default are stored, so the registry of an
// installation that never touched the setting is simply absent.
type TrafficRatios map[string]int

// For returns the ratio that applies to nodeID.
func (r TrafficRatios) For(nodeID string) int {
	if percent, ok := r[normalize(nodeID)]; ok && ValidateTrafficRatio(percent) == nil {
		return percent
	}
	return DefaultTrafficRatio
}

// ValidateTrafficRatio reports whether percent can be stored.
func ValidateTrafficRatio(percent int) error {
	if percent < MinTrafficRatio || percent > DefaultTrafficRatio {
		return fmt.Errorf("relay traffic ratio must be between %d and %d", MinTrafficRatio, DefaultTrafficRatio)
	}
	return nil
}

type ratioEntry struct {
	NodeID  string
	Percent int
}

func ratiosPath(layout paths.Layout) string {
	if layout.Root == "" {
		layout = paths.DefaultLayout()
	}
	return filepath.Join(layout.StateDir, ratiosDir)
}

// LoadTrafficRatios reads every recorded ratio. A node without one is not in
// the map; TrafficRatios.For answers the default for it.
func LoadTrafficRatios(layout paths.Layout) (TrafficRatios, error) {
	entries, err := state.LoadEntryDirs(ratiosPath(layout), decodeRatio)
	if err != nil {
		return nil, err
	}
	ratios := make(TrafficRatios, len(entries))
	for _, entry := range entries {
		if entry.NodeID == "" || ValidateTrafficRatio(entry.Percent) != nil {
			continue
		}
		ratios[entry.NodeID] = entry.Percent
	}
	return ratios, nil
}

// SetTrafficRatio records percent for every node in nodeIDs. Setting the
// default drops the entry rather than storing it.
func SetTrafficRatio(layout paths.Layout, nodeIDs []string, percent int) error {
	if err := ValidateTrafficRatio(percent); err != nil {
		return err
	}
	targets := make(map[string]struct{}, len(nodeIDs))
	order := make([]string, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		id = normalize(id)
		if id == "" {
			continue
		}
		if _, duplicate := targets[id]; !duplicate {
			targets[id] = struct{}{}
			order = append(order, id)
		}
	}
	if len(order) == 0 {
		return fmt.Errorf("a relay traffic ratio needs at least one node")
	}
	_, err := transactRatios(layout, func(list []ratioEntry) ([]ratioEntry, error) {
		kept := make([]ratioEntry, 0, len(list)+len(order))
		for _, entry := range list {
			if _, replaced := targets[entry.NodeID]; !replaced {
				kept = append(kept, entry)
			}
		}
		if percent == DefaultTrafficRatio {
			return kept, nil
		}
		for _, id := range order {
			kept = append(kept, ratioEntry{NodeID: id, Percent: percent})
		}
		return kept, nil
	})
	return err
}

// dropTrafficRatio forgets a node that left the fleet, so a later node cannot
// inherit its ratio through a recycled ID.
func dropTrafficRatio(layout paths.Layout, nodeID string) error {
	_, err := transactRatios(layout, func(list []ratioEntry) ([]ratioEntry, error) {
		kept := make([]ratioEntry, 0, len(list))
		for _, entry := range list {
			if entry.NodeID != nodeID {
				kept = append(kept, entry)
			}
		}
		return kept, nil
	})
	return err
}

func transactRatios(layout paths.Layout, mutate func([]ratioEntry) ([]ratioEntry, error)) ([]ratioEntry, error) {
	return state.TransactEntryDirs(ratiosPath(layout), decodeRatio, encodeRatio, mutate)
}

func decodeRatio(root string) ratioEntry {
	percent, _ := strconv.Atoi(state.ReadEntryValue(root, "percent", ""))
	return ratioEntry{
		NodeID:  normalize(state.ReadEntryValue(root, "node_id", "")),
		Percent: percent,
	}
}

func encodeRatio(e ratioEntry) map[string]string {
	return map[string]string{
		"node_id": normalize(e.NodeID),
		"percent": strconv.Itoa(e.Percent),
	}
}
