package ui

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/C5Hwang/singbox-deploy/internal/deploy"
	"github.com/C5Hwang/singbox-deploy/internal/hubctl"
	"github.com/C5Hwang/singbox-deploy/internal/monitor"
	"github.com/C5Hwang/singbox-deploy/internal/nodes"
	"github.com/C5Hwang/singbox-deploy/internal/paths"
	"github.com/C5Hwang/singbox-deploy/internal/relay"
	"github.com/C5Hwang/singbox-deploy/internal/relaylinks"
	"github.com/C5Hwang/singbox-deploy/internal/system"
)

type relayPhase int

const (
	relayPhaseMenu relayPhase = iota
	relayPhaseLanding
	relayPhaseRelay
	// relayPhaseRatio is the relay traffic ratio form: which nodes, then the
	// percentage.
	relayPhaseRatio
	relayPhaseConfirm
	relayPhaseRunning
	relayPhaseDone
)

type relayAction int

const (
	relayActionAdd relayAction = iota
	relayActionChange
	relayActionRemove
	relayActionRatio
	relayActionResetLatency
)

const (
	relayFieldRatioNodes   = "relay_ratio_nodes"
	relayFieldRatioPercent = "relay_ratio_percent"
)

var (
	relayUILayout = paths.DefaultLayout
	// relayLoadState reads the registry and the fleet the pickers are built
	// from. It is one seam so a test can describe a whole fleet at once.
	relayLoadState = loadRelayState
	// relayApplyChange performs the registry write, the data-plane reinstall,
	// and the republish as one recorded operation.
	relayApplyChange = applyRelayChange
	// relayLoadRatios reads each node's relay traffic ratio.
	relayLoadRatios = relaylinks.LoadTrafficRatios
	// relayApplyRatio records a ratio and converges the fleet on it.
	relayApplyRatio = applyRelayRatio
)

// relayChange is one edit to the relay registry, together with every relay
// whose ruleset has to be reinstalled because of it.
type relayChange struct {
	// LandingID names the node being fronted, or un-fronted when Remove is set.
	LandingID string
	Remove    bool
	Link      relaylinks.Link
	// Relays lists the relays to reinstall: the new one, and the one a moved or
	// removed landing node left behind. Order is not significant.
	Relays []string
}

type relayManager struct {
	phase  relayPhase
	action relayAction

	width  int
	height int

	links     []relaylinks.Link
	endpoints []hubctl.RelayEndpoint
	loadErr   error
	fieldErr  string

	cursor int
	// candidates is the list the current picker shows.
	candidates []hubctl.RelayEndpoint
	// selected holds the landing nodes ticked in a multi-select picker, keyed
	// by node ID so it survives the list being rebuilt underneath it.
	selected map[string]bool

	landingID string
	relayID   string
	// previousRelayID is the relay a moved landing node is leaving, whose rules
	// have to be withdrawn alongside installing the new one's.
	previousRelayID string
	forwards        []relaylinks.Forward

	// ratios is each node's relay traffic ratio as the registry has it.
	ratios relaylinks.TrafficRatios
	// form collects the ratio action's two answers; ratioOptions is the node
	// list its multi-choice field was built from.
	form         parameterForm
	ratioOptions []groupMember
	// ratioNodes and ratioPercent are what the confirm screen is about to
	// commit.
	ratioNodes   []string
	ratioPercent int

	commandRun
}

func newRelayManager() *relayManager {
	// The menu opens on a group heading, so the cursor starts past it.
	rm := &relayManager{phase: relayPhaseMenu, cursor: 1, form: newParameterForm(nil), commandRun: newCommandRun()}
	rm.reload()
	return rm
}

func (rm *relayManager) reload() {
	layout := relayUILayout()
	rm.links, rm.endpoints, rm.loadErr = relayLoadState(layout)
	ratios, err := relayLoadRatios(layout)
	if err != nil && rm.loadErr == nil {
		rm.loadErr = err
	}
	rm.ratios = ratios
}

func loadRelayState(layout paths.Layout) ([]relaylinks.Link, []hubctl.RelayEndpoint, error) {
	links, err := relaylinks.Load(layout)
	if err != nil {
		return nil, nil, err
	}
	endpoints, err := (&hubctl.Controller{Layout: layout, ExpectedVersion: toolVersion}).RelayEndpoints()
	if err != nil {
		return nil, nil, err
	}
	return links, endpoints, nil
}

func (rm *relayManager) setSize(width, height int) {
	rm.width = width
	rm.height = height
	rm.form.setSize(width, height)
	rm.commandRun.setSize(width, height)
}

// relayActions is the menu, with the entries that need an existing link hidden
// while there is none.
func (rm *relayManager) relayActions() []actionItem[relayAction] {
	items := []actionItem[relayAction]{
		{separator: true, label: "Links"},
		{action: relayActionAdd, label: "Add relay"},
	}
	if len(rm.links) > 0 {
		items = append(items,
			actionItem[relayAction]{action: relayActionChange, label: "Change relay"},
			actionItem[relayAction]{action: relayActionRemove, label: "Remove relay"},
		)
	}
	// The ratio belongs to a node rather than to a link, so it can be set
	// before the node relays for anyone.
	if len(rm.endpoints) > 0 {
		items = append(items,
			actionItem[relayAction]{separator: true, label: "Limits"},
			actionItem[relayAction]{action: relayActionRatio, label: "Relay traffic ratio"},
		)
	}
	if len(rm.links) > 0 {
		items = append(items,
			actionItem[relayAction]{separator: true, label: "Recorded data"},
			actionItem[relayAction]{action: relayActionResetLatency, label: "Clear relay latency history"},
		)
	}
	return items
}

// landingCandidates lists the nodes that can be fronted. A node that already has
// a relay is left out, as the operator asked; so is one that relays for someone
// else, because chaining is refused.
func (rm *relayManager) landingCandidates() []hubctl.RelayEndpoint {
	var out []hubctl.RelayEndpoint
	for _, endpoint := range rm.endpoints {
		if !relayEndpointUsable(endpoint) || len(endpoint.Protocols) == 0 {
			continue
		}
		if relaylinks.IsLanding(rm.links, endpoint.ID) || relaylinks.IsRelay(rm.links, endpoint.ID) {
			continue
		}
		out = append(out, endpoint)
	}
	return out
}

// frontedNodes lists the nodes that already have a relay, for the change and
// remove flows.
func (rm *relayManager) frontedNodes() []hubctl.RelayEndpoint {
	var out []hubctl.RelayEndpoint
	for _, link := range rm.links {
		if endpoint, ok := hubctl.RelayEndpointByID(rm.endpoints, link.LandingID); ok {
			out = append(out, endpoint)
		}
	}
	return out
}

// relayCandidates lists the nodes that can front landingID. A node that is
// itself fronted cannot relay, and a node cannot relay for itself; a node that
// already relays for others can take on another.
func (rm *relayManager) relayCandidates(landingID string) []hubctl.RelayEndpoint {
	var out []hubctl.RelayEndpoint
	for _, endpoint := range rm.endpoints {
		if !relayEndpointUsable(endpoint) || endpoint.ID == landingID {
			continue
		}
		if relaylinks.IsLanding(rm.links, endpoint.ID) {
			continue
		}
		out = append(out, endpoint)
	}
	return out
}

// relayEndpointUsable reports whether a node can take part in a relay link at
// all: the ruleset needs a running deployment, and the forwarding needs a name
// to resolve.
func relayEndpointUsable(endpoint hubctl.RelayEndpoint) bool {
	return endpoint.Installed && strings.TrimSpace(endpoint.Domain) != ""
}

func (rm *relayManager) Update(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		rm.setSize(msg.Width, msg.Height)
	case runMsg:
		return rm.handleRun(msg), false
	case tea.KeyMsg:
		return rm.handleKey(msg)
	case tea.MouseMsg:
		rm.handleLogWheel(msg.Button, rm.phase == relayPhaseRunning || (rm.phase == relayPhaseDone && rm.runErr != nil))
	default:
		if rm.phase == relayPhaseRatio {
			return rm.form.updateInput(msg), false
		}
	}
	return nil, false
}

func (rm *relayManager) handleKey(msg tea.KeyMsg) (tea.Cmd, bool) {
	switch rm.phase {
	case relayPhaseMenu:
		return rm.handleMenuKey(msg)
	case relayPhaseLanding, relayPhaseRelay:
		return rm.handlePickerKey(msg)
	case relayPhaseRatio:
		cmd, _, _ := rm.form.handleKey(msg, parameterFormKeyHandlers{
			Complete: rm.completeRatioForm,
			Back: func() {
				if !rm.form.previousField() {
					rm.back()
				}
			},
			Cancel: func() (tea.Cmd, bool) { rm.toMenu(); return nil, false },
		})
		return cmd, false
	case relayPhaseConfirm:
		return rm.handleConfirmKey(msg)
	case relayPhaseRunning:
		if msg.String() == "enter" && rm.runComplete {
			rm.phase = relayPhaseDone
		} else {
			rm.handleScrollKey(msg.String(), rm.logViewportHeight())
		}
	case relayPhaseDone:
		return rm.handleDoneKey(msg.String())
	}
	return nil, false
}

func (rm *relayManager) handleMenuKey(msg tea.KeyMsg) (tea.Cmd, bool) {
	items := rm.relayActions()
	cmd, done, handled := handleSelectionKey(msg, selectionKeyHandlers{
		Move: func(delta int) {
			rm.cursor = moveActionCursor(rm.cursor, items, delta)
			rm.fieldErr = ""
		},
		Confirm: func() (tea.Cmd, bool) {
			if idx, ok := selectedIndex(rm.cursor, len(items)); ok {
				rm.startAction(items[idx].action)
			}
			return nil, false
		},
		Cancel: func() (tea.Cmd, bool) { return nil, true },
	})
	if handled {
		return cmd, done
	}
	return nil, false
}

// startAction opens the landing-node picker for the chosen action, refusing up
// front when the fleet has nothing to offer it.
func (rm *relayManager) startAction(action relayAction) {
	rm.action = action
	rm.fieldErr = ""
	rm.landingID, rm.relayID, rm.previousRelayID, rm.forwards = "", "", "", nil
	rm.selected = map[string]bool{}
	if action == relayActionRatio {
		rm.beginRatioForm()
		return
	}
	if action == relayActionAdd {
		rm.candidates = rm.landingCandidates()
		if len(rm.candidates) == 0 {
			rm.fieldErr = "no node can be fronted: a landing node has to be installed, have a domain, serve at least one protocol, and not already take part in a relay"
			return
		}
	} else {
		// Every other action starts from a link that already exists, and a link
		// is named by the node it fronts.
		rm.candidates = rm.frontedNodes()
		if len(rm.candidates) == 0 {
			rm.fieldErr = "no node has a relay yet"
			return
		}
	}
	rm.cursor = 0
	rm.phase = relayPhaseLanding
}

func (rm *relayManager) handlePickerKey(msg tea.KeyMsg) (tea.Cmd, bool) {
	handlers := selectionKeyHandlers{
		Move: func(delta int) {
			rm.cursor = moveSelection(rm.cursor, len(rm.candidates), delta)
			rm.fieldErr = ""
		},
		Confirm: func() (tea.Cmd, bool) { return rm.confirmPick(), false },
		Back:    func() (tea.Cmd, bool) { rm.back(); return nil, false },
		Cancel:  func() (tea.Cmd, bool) { rm.back(); return nil, false },
	}
	if rm.pickerIsMulti() {
		handlers.Toggle = rm.toggleCandidate
	}
	cmd, done, handled := handleSelectionKey(msg, handlers)
	if handled {
		return cmd, done
	}
	return nil, false
}

// pickerIsMulti reports whether the picker on screen takes more than one node.
// Clearing recorded history is the only action that does: it edits no topology,
// so there is nothing to order or to reconcile between the links, and an
// operator tidying a chart usually means several of them at once.
func (rm *relayManager) pickerIsMulti() bool {
	return rm.phase == relayPhaseLanding && rm.action == relayActionResetLatency
}

func (rm *relayManager) toggleCandidate() {
	idx, ok := selectedIndex(rm.cursor, len(rm.candidates))
	if !ok {
		return
	}
	if rm.selected == nil {
		rm.selected = map[string]bool{}
	}
	id := rm.candidates[idx].ID
	if rm.selected[id] {
		delete(rm.selected, id)
	} else {
		rm.selected[id] = true
	}
	rm.fieldErr = ""
}

// selectedLandingIDs lists the ticked links in registry order, so the
// confirmation, the progress log, and the summary all name them the same way
// however the operator ticked them.
func (rm *relayManager) selectedLandingIDs() []string {
	ids := make([]string, 0, len(rm.selected))
	for _, link := range rm.links {
		if rm.selected[link.LandingID] {
			ids = append(ids, link.LandingID)
		}
	}
	return ids
}

func (rm *relayManager) confirmPick() tea.Cmd {
	// A multi picker reads its tick set, not its cursor: what is highlighted is
	// not what was chosen.
	if rm.pickerIsMulti() {
		if len(rm.selectedLandingIDs()) == 0 {
			rm.fieldErr = "select at least one link to clear"
			return nil
		}
		rm.phase = relayPhaseConfirm
		return nil
	}
	idx, ok := selectedIndex(rm.cursor, len(rm.candidates))
	if !ok {
		return nil
	}
	picked := rm.candidates[idx]
	if rm.phase == relayPhaseRelay {
		rm.relayID = picked.ID
		if err := rm.planForwards(); err != nil {
			rm.fieldErr = err.Error()
			return nil
		}
		rm.phase = relayPhaseConfirm
		return nil
	}

	rm.landingID = picked.ID
	if link, found := relaylinks.Find(rm.links, picked.ID); found {
		rm.previousRelayID = link.RelayID
	}
	// Remove picks no relay: it withdraws the link that already names one.
	if rm.action == relayActionRemove {
		rm.phase = relayPhaseConfirm
		return nil
	}
	rm.candidates = rm.relayCandidates(picked.ID)
	if len(rm.candidates) == 0 {
		rm.fieldErr = "no node can relay for " + picked.Name + ": a relay has to be installed, have a domain, and not be fronted itself"
		return nil
	}
	rm.cursor = 0
	rm.phase = relayPhaseRelay
	return nil
}

// planForwards generates the relay's listen ports and checks the resulting link
// against the registry, so a selection that cannot be stored is refused while
// the operator is still choosing rather than half way through provisioning.
func (rm *relayManager) planForwards() error {
	landing, ok := hubctl.RelayEndpointByID(rm.endpoints, rm.landingID)
	if !ok {
		return fmt.Errorf("landing node is no longer in the fleet")
	}
	relayNode, ok := hubctl.RelayEndpointByID(rm.endpoints, rm.relayID)
	if !ok {
		return fmt.Errorf("relay node is no longer in the fleet")
	}
	targets := make([]relaylinks.Target, 0, len(landing.Protocols))
	for _, protocol := range landing.Protocols {
		targets = append(targets, relaylinks.Target{Protocol: protocol.Protocol})
	}
	forwards, err := relaylinks.AllocateForwards(rm.links, relayNode.ID, relayNode.ReservedPorts, targets)
	if err != nil {
		return err
	}
	link := relaylinks.Link{LandingID: rm.landingID, RelayID: rm.relayID, Forwards: forwards}
	if err := relaylinks.Validate(rm.links, link); err != nil {
		return err
	}
	rm.forwards = forwards
	return nil
}

func (rm *relayManager) back() {
	rm.fieldErr = ""
	switch rm.phase {
	case relayPhaseRelay:
		rm.candidates = relayLandingPickerList(rm)
		rm.cursor = 0
		rm.phase = relayPhaseLanding
	case relayPhaseConfirm:
		if rm.action == relayActionRatio {
			rm.form.backToLastField()
			rm.phase = relayPhaseRatio
			return
		}
		if rm.action == relayActionRemove || rm.action == relayActionResetLatency {
			rm.candidates = rm.frontedNodes()
			rm.cursor = 0
			rm.phase = relayPhaseLanding
			return
		}
		rm.candidates = rm.relayCandidates(rm.landingID)
		rm.cursor = 0
		rm.phase = relayPhaseRelay
	default:
		rm.toMenu()
	}
}

func (rm *relayManager) toMenu() {
	rm.fieldErr = ""
	rm.cursor = rm.actionCursor(rm.action)
	rm.phase = relayPhaseMenu
}

// ratioNodeOptions lists every fleet member, the hub first, each with the role
// it plays in the registry and the ratio it has now.
func (rm *relayManager) ratioNodeOptions() []groupMember {
	options := make([]groupMember, 0, len(rm.endpoints))
	for _, endpoint := range rm.endpoints {
		label := rm.nodeName(endpoint.ID)
		if link, fronted := relaylinks.Find(rm.links, endpoint.ID); fronted {
			label += " · via " + rm.nodeName(link.RelayID)
		} else if served := relaylinks.ServedBy(rm.links, endpoint.ID); len(served) > 0 {
			label += fmt.Sprintf(" · relays %d node%s", len(served), plural(len(served)))
		}
		label += fmt.Sprintf(" · %d%%", rm.ratios.For(endpoint.ID))
		options = append(options, groupMember{id: endpoint.ID, label: optionLabel(label)})
	}
	return options
}

// beginRatioForm opens the two questions the ratio action asks. Nothing starts
// ticked: the nodes that relay today are not necessarily the ones being edited,
// and a ratio written to a node by default would be a change nobody chose.
func (rm *relayManager) beginRatioForm() {
	rm.ratioNodes, rm.ratioPercent = nil, 0
	rm.ratioOptions = rm.ratioNodeOptions()
	fields := []field{
		{
			key:         relayFieldRatioNodes,
			label:       "Nodes to set the relay traffic ratio for",
			options:     groupMemberLabels(rm.ratioOptions),
			multi:       true,
			hideDefault: true,
			note:        "Each row ends with the node's current ratio.",
		},
		{
			key:   relayFieldRatioPercent,
			label: "Relay traffic ratio (%)",
			// The first ticked node's ratio is offered back, so reopening the
			// form on one node shows what it has rather than a fixed 100.
			defFunc: func(vals map[string]string) string {
				ids := groupMemberIDs(rm.ratioOptions, vals[relayFieldRatioNodes])
				if len(ids) == 0 {
					return strconv.Itoa(relaylinks.DefaultTrafficRatio)
				}
				return strconv.Itoa(rm.ratios.For(ids[0]))
			},
			note: "How much of its traffic limit a node may use before it stops relaying, from 1 to 100.",
		},
	}
	rm.form.begin(fields, nil, rm.validateRatioField)
	rm.phase = relayPhaseRatio
}

func (rm *relayManager) validateRatioField(f field, value string, _ map[string]string) error {
	switch f.key {
	case relayFieldRatioNodes:
		if len(groupMemberIDs(rm.ratioOptions, value)) == 0 {
			return fmt.Errorf("tick at least one node")
		}
	case relayFieldRatioPercent:
		_, err := parseRelayRatio(value)
		return err
	}
	return nil
}

// parseRelayRatio reads the percentage as typed, with or without its sign.
func parseRelayRatio(value string) (int, error) {
	percent, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "%")))
	if err != nil {
		return 0, fmt.Errorf("relay traffic ratio must be a whole number between %d and %d",
			relaylinks.MinTrafficRatio, relaylinks.DefaultTrafficRatio)
	}
	if err := relaylinks.ValidateTrafficRatio(percent); err != nil {
		return 0, err
	}
	return percent, nil
}

func (rm *relayManager) completeRatioForm() {
	percent, err := parseRelayRatio(rm.form.values[relayFieldRatioPercent])
	if err != nil {
		rm.fieldErr = err.Error()
		return
	}
	rm.ratioNodes = groupMemberIDs(rm.ratioOptions, rm.form.values[relayFieldRatioNodes])
	rm.ratioPercent = percent
	rm.phase = relayPhaseConfirm
}

func (rm *relayManager) actionCursor(action relayAction) int {
	for i, item := range rm.relayActions() {
		if !item.separator && item.action == action {
			return i
		}
	}
	return 1
}

func relayLandingPickerList(rm *relayManager) []hubctl.RelayEndpoint {
	if rm.action == relayActionAdd {
		return rm.landingCandidates()
	}
	return rm.frontedNodes()
}

func (rm *relayManager) handleConfirmKey(msg tea.KeyMsg) (tea.Cmd, bool) {
	cmd, done, handled := handleSelectionKey(msg, selectionKeyHandlers{
		ConfirmYes: true,
		CancelNo:   true,
		Confirm:    func() (tea.Cmd, bool) { return rm.startRun(), false },
		Back:       func() (tea.Cmd, bool) { rm.back(); return nil, false },
		Cancel:     func() (tea.Cmd, bool) { rm.back(); return nil, false },
	})
	if handled {
		return cmd, done
	}
	return nil, false
}

// change describes the edit the confirm screen is about to commit.
func (rm *relayManager) change() relayChange {
	touched := []string{}
	if rm.relayID != "" {
		touched = append(touched, rm.relayID)
	}
	if rm.previousRelayID != "" && rm.previousRelayID != rm.relayID {
		touched = append(touched, rm.previousRelayID)
	}
	if rm.action == relayActionRemove {
		return relayChange{LandingID: rm.landingID, Remove: true, Relays: touched}
	}
	return relayChange{
		LandingID: rm.landingID,
		Link:      relaylinks.Link{LandingID: rm.landingID, RelayID: rm.relayID, Forwards: rm.forwards},
		Relays:    touched,
	}
}

func (rm *relayManager) startRun() tea.Cmd {
	if rm.action == relayActionResetLatency {
		return rm.startLatencyResetRun()
	}
	if rm.action == relayActionRatio {
		return rm.startRatioRun()
	}
	rm.phase = relayPhaseRunning
	rm.resetRun(make(chan runMsg, 64))
	ch := rm.ch
	logs := &logWriter{ch: ch}
	layout := relayUILayout()
	change := rm.change()
	go func() {
		err := relayApplyChange(context.Background(), layout, change, logs, runProgressSender(ch))
		ch <- runMsg{done: true, err: err}
	}()
	return rm.waitForRun()
}

// startRatioRun records the ratio and has the hub act on it straight away,
// rather than leaving a relay that is already past its new ratio forwarding
// until the monitor's next refresh.
func (rm *relayManager) startRatioRun() tea.Cmd {
	rm.phase = relayPhaseRunning
	rm.resetRun(make(chan runMsg, 64))
	ch := rm.ch
	logs := &logWriter{ch: ch}
	layout := relayUILayout()
	nodeIDs, percent := append([]string(nil), rm.ratioNodes...), rm.ratioPercent
	go func() {
		err := relayApplyRatio(context.Background(), layout, nodeIDs, percent, logs, runProgressSender(ch))
		ch <- runMsg{done: true, err: err}
	}()
	return rm.waitForRun()
}

// applyRelayRatio writes the ratio and converges the relay topology on it: a
// relay now at or past its ratio has its forwarding withdrawn and its landing
// nodes republished at their own addresses, and one the new ratio lets back in
// is reinstalled.
//
// The registry write is its own step for the same reason a link edit's is. The
// stored ratio is what the monitor's periodic reconcile converges on, so a
// relay that cannot be reached now is retried without the operator.
func applyRelayRatio(ctx context.Context, layout paths.Layout, nodeIDs []string, percent int, log io.Writer, progress func(deploy.Event)) error {
	ctrl := &hubctl.Controller{
		Layout:          layout,
		Runner:          system.NewExecRunner(log),
		ExpectedVersion: toolVersion,
	}
	return deploy.RunSteps(ctx, progress, []deploy.Step{
		{
			Label:  "Relay traffic ratio",
			Detail: fmt.Sprintf("record %d%% for %d node%s", percent, len(nodeIDs), plural(len(nodeIDs))),
			Run: func(context.Context) error {
				return relaylinks.SetTrafficRatio(layout, nodeIDs, percent)
			},
		},
		{
			Label:  "Relay topology",
			Detail: "stand down or restore the links the new ratio affects",
			Run:    func(ctx context.Context) error { return ctrl.ReconcileRelayPublication(ctx) },
		},
	})
}

// startLatencyResetRun clears the probe history of every link the operator
// ticked. The samples live on the relay, because the relay is what measures the
// route to its landing nodes, so that is the node each clear is aimed at —
// named by the link it belongs to, not by a second question.
func (rm *relayManager) startLatencyResetRun() tea.Cmd {
	layout := relayUILayout()
	targets, err := rm.relayResetTargets(layout)
	if err != nil {
		rm.fieldErr = err.Error()
		return nil
	}
	rm.phase = relayPhaseRunning
	rm.resetRun(make(chan runMsg, 64))
	ch := rm.ch
	logs := &logWriter{ch: ch}
	go func() {
		err := resetMonitorHistoryRun(
			context.Background(), layout, targets,
			monitor.ResetScopeRelayLatency, logs, runProgressSender(ch),
		)
		ch <- runMsg{done: true, err: err}
	}()
	return rm.waitForRun()
}

// relayResetTargets resolves every ticked link onto the node its clear runs
// against, refusing the whole run if any one of them cannot be reached rather
// than deleting part of what was asked for. Two links carried by the same relay
// stay separate targets: the relay records a probe series per landing node, and
// only the named one goes.
func (rm *relayManager) relayResetTargets(layout paths.Layout) ([]resetTarget, error) {
	ids := rm.selectedLandingIDs()
	if len(ids) == 0 {
		return nil, fmt.Errorf("select at least one link to clear")
	}
	spokes, err := nodes.Load(layout)
	if err != nil {
		return nil, fmt.Errorf("reload spoke registry: %w", err)
	}
	targets := make([]resetTarget, 0, len(ids))
	for _, id := range ids {
		link, found := relaylinks.Find(rm.links, id)
		if !found {
			return nil, fmt.Errorf("%s is no longer relayed", rm.nodeName(id))
		}
		relayName := rm.nodeName(link.RelayID)
		target, err := relayResetTarget(spokes, link.RelayID, relayName)
		if err != nil {
			return nil, err
		}
		target.label = rm.nodeName(id) + " via " + relayName
		target.probe = relay.PingTargetID(id)
		targets = append(targets, target)
	}
	return targets, nil
}

// relayResetTarget resolves the relay half of a link onto the node a clear runs
// against: the hub itself, or an installed spoke reached over the overlay.
func relayResetTarget(spokes []nodes.Node, relayID, name string) (resetTarget, error) {
	if relayID == "" {
		return resetTarget{}, fmt.Errorf("this node has no relay to clear")
	}
	if relayID == relaylinks.HubNodeID {
		return resetTarget{hub: true}, nil
	}
	for _, node := range spokes {
		if node.ID != relayID {
			continue
		}
		if !node.Installed {
			return resetTarget{}, fmt.Errorf("relay %s is not installed, so it has no recorded history to clear", name)
		}
		return resetTarget{node: node}, nil
	}
	return resetTarget{}, fmt.Errorf("relay %s is no longer in the fleet", name)
}

// applyRelayChange writes the registry entry, reinstalls the data plane on
// every relay the edit touched, and republishes the subscriptions.
//
// The registry write is its own step so a relay that cannot be reached does not
// make the edit look rejected: the stored topology is what every later refresh
// and reboot converges on, and the failed relay is retried by reapplying.
func applyRelayChange(ctx context.Context, layout paths.Layout, change relayChange, log io.Writer, progress func(deploy.Event)) error {
	ctrl := &hubctl.Controller{
		Layout:          layout,
		Runner:          system.NewExecRunner(log),
		ExpectedVersion: toolVersion,
	}
	steps := []deploy.Step{{
		Label:  "Relay registry",
		Detail: "record which node fronts which",
		Run: func(context.Context) error {
			if change.Remove {
				return relaylinks.Remove(layout, change.LandingID)
			}
			return relaylinks.Set(layout, change.Link)
		},
	}}
	for _, relayID := range change.Relays {
		steps = append(steps, deploy.Step{
			Label:  "Forwarding",
			Detail: "install the forwarding rules on " + relayID,
			Run: func(ctx context.Context) error {
				return ctrl.ApplyRelayFor(ctx, relayID, log)
			},
		})
	}
	steps = append(steps, deploy.Step{
		Label:  "Subscriptions",
		Detail: "republish every subscription group",
		Run:    func(ctx context.Context) error { return ctrl.RefreshSubscriptions(ctx) },
	})
	return deploy.RunSteps(ctx, progress, steps)
}

func (rm *relayManager) handleRun(msg runMsg) tea.Cmd { return handleCommandRun(rm, msg) }

func (rm *relayManager) runState() *commandRun { return &rm.commandRun }

func (rm *relayManager) markRunFailed() { rm.phase = relayPhaseDone }

func (rm *relayManager) View() string {
	switch rm.phase {
	case relayPhaseMenu:
		return rm.menuView()
	case relayPhaseLanding:
		return rm.pickerView("Relay · Landing node", rm.landingPrompt())
	case relayPhaseRelay:
		return rm.pickerView("Relay · Relay node", "Choose the node that forwards to it. Its traffic is passed through untouched, so the landing node still terminates TLS.")
	case relayPhaseRatio:
		view := rm.form.View("Relay · Traffic ratio")
		if rm.fieldErr != "" {
			view += "\n" + flowErr.Render(rm.fieldErr)
		}
		return view
	case relayPhaseConfirm:
		return rm.confirmView()
	case relayPhaseRunning:
		return commandRunningView(rm, "Relay · Running")
	case relayPhaseDone:
		if rm.runErr != nil {
			return commandFailedView(rm, rm.failureTitle())
		}
		return flowOK.Render(rm.successTitle()) + "\n\n" + renderSummary(rm.summaryRows())
	default:
		return ""
	}
}

// The clearing action changes nothing about the topology, so it must not report
// that it did.
func (rm *relayManager) successTitle() string {
	switch rm.action {
	case relayActionResetLatency:
		return "Relay latency history cleared"
	case relayActionRatio:
		return "Relay traffic ratio updated"
	}
	return "Relay updated"
}

func (rm *relayManager) failureTitle() string {
	switch rm.action {
	case relayActionResetLatency:
		return "Clearing the relay latency history failed"
	case relayActionRatio:
		return "Setting the relay traffic ratio failed"
	}
	return "Relay change failed"
}

func (rm *relayManager) landingPrompt() string {
	switch rm.action {
	case relayActionAdd:
		return "Choose the node to be fronted. Its subscription entries will point at the relay you pick next."
	case relayActionRemove:
		return "Choose the node to stop fronting. Its subscription entries go back to its own address."
	case relayActionResetLatency:
		return "Choose the fronted nodes whose latency history you want to clear. Only the picked links' probes on their relays are deleted."
	default:
		return "Choose the node whose relay you want to change."
	}
}

func (rm *relayManager) menuView() string {
	var b strings.Builder
	b.WriteString(flowTitle.Render("Relay") + "\n\n")
	b.WriteString(renderSummary(rm.linkRows()) + "\n")
	if rm.loadErr != nil {
		b.WriteString("\n" + flowErr.Render(rm.loadErr.Error()) + "\n")
	}
	if rm.fieldErr != "" {
		b.WriteString("\n" + flowErr.Render(rm.fieldErr) + "\n")
	}
	b.WriteString("\n" + renderActionList(rm.relayActions(), rm.cursor))
	return b.String()
}

// linkRows describes the current topology, one row per fronted node, then one
// per node whose relay traffic ratio is not the default. A node at the default
// relays until its quota is spent, which is what a relay does when nothing says
// otherwise, so it gets no row.
func (rm *relayManager) linkRows() []summaryLine {
	var rows []summaryLine
	if len(rm.links) == 0 {
		rows = append(rows, summaryText("No node is relayed. Every node is reached at its own address."))
	}
	for _, link := range rm.links {
		rows = append(rows, summaryRow(rm.nodeName(link.LandingID),
			fmt.Sprintf("via %s (%d port%s)", rm.nodeName(link.RelayID), len(link.Forwards), plural(len(link.Forwards)))))
	}
	for _, endpoint := range rm.endpoints {
		if percent := rm.ratios.For(endpoint.ID); percent != relaylinks.DefaultTrafficRatio {
			rows = append(rows, summaryRow(rm.nodeName(endpoint.ID),
				fmt.Sprintf("relays up to %d%% of its traffic limit", percent)))
		}
	}
	return rows
}

func (rm *relayManager) nodeName(id string) string {
	if endpoint, ok := hubctl.RelayEndpointByID(rm.endpoints, id); ok && endpoint.Name != "" {
		return endpoint.Name
	}
	return id
}

func (rm *relayManager) pickerView(title, prompt string) string {
	var b strings.Builder
	b.WriteString(flowTitle.Render(title) + "\n\n")
	b.WriteString(dimStyle.Render(prompt) + "\n")
	if rm.fieldErr != "" {
		b.WriteString("\n" + flowErr.Render(rm.fieldErr) + "\n")
	}
	b.WriteString("\n")
	multi := rm.pickerIsMulti()
	for i, endpoint := range rm.candidates {
		row := relayCandidateRow(rm, endpoint)
		if multi {
			row = checkbox(rm.selected[endpoint.ID]) + " " + row
		}
		b.WriteString(cursorRow(row, i == rm.cursor) + "\n")
	}
	return b.String()
}

func relayCandidateRow(rm *relayManager, endpoint hubctl.RelayEndpoint) string {
	detail := endpoint.Domain
	if link, found := relaylinks.Find(rm.links, endpoint.ID); found {
		detail += "  " + dimStyle.Render("via "+rm.nodeName(link.RelayID))
	} else if served := relaylinks.ServedBy(rm.links, endpoint.ID); len(served) > 0 {
		detail += "  " + dimStyle.Render(fmt.Sprintf("already relays %d node%s", len(served), plural(len(served))))
	}
	return fmt.Sprintf("%-24s %s", endpoint.Name, detail)
}

func (rm *relayManager) confirmView() string {
	var b strings.Builder
	b.WriteString(flowTitle.Render("Relay · Confirm") + "\n\n")
	b.WriteString(renderSummary(rm.summaryRows()) + "\n")
	if rm.fieldErr != "" {
		b.WriteString("\n" + flowErr.Render(rm.fieldErr) + "\n")
	}
	return b.String()
}

func (rm *relayManager) summaryRows() []summaryLine {
	if rm.action == relayActionResetLatency {
		return rm.resetSummaryRows()
	}
	if rm.action == relayActionRatio {
		return rm.ratioSummaryRows()
	}
	rows := []summaryLine{summaryRow("Landing node", rm.nodeName(rm.landingID))}
	if rm.action == relayActionRemove {
		rows = append(rows,
			summaryRow("Relay", rm.nodeName(rm.previousRelayID)+" (removed)"),
			summaryBlank(),
			summaryText("Its subscription entries go back to its own address. The node keeps its name, so a client only has to refetch."),
		)
		return rows
	}
	rows = append(rows, summaryRow("Relay", rm.nodeName(rm.relayID)))
	if rm.previousRelayID != "" && rm.previousRelayID != rm.relayID {
		rows = append(rows, summaryRow("Replaces", rm.nodeName(rm.previousRelayID)))
	}
	rows = append(rows, summaryBlank(), summaryText("Generated forwarding ports:"))
	landing, _ := hubctl.RelayEndpointByID(rm.endpoints, rm.landingID)
	for _, forward := range rm.forwards {
		target := "not served"
		if port, served := landing.ProtocolPort(forward.Protocol); served {
			target = strconv.Itoa(port)
		}
		rows = append(rows, summaryIndentedRow(2, string(forward.Protocol),
			fmt.Sprintf("%s/%d → %s", forward.Network, forward.RelayPort, target)))
	}
	return rows
}

// ratioSummaryRows names every node the ratio is being set on, each beside the
// ratio it is leaving.
func (rm *relayManager) ratioSummaryRows() []summaryLine {
	rows := []summaryLine{
		summaryRow("Relay traffic ratio", fmt.Sprintf("%d%%", rm.ratioPercent)),
		summaryRow("Nodes", strconv.Itoa(len(rm.ratioNodes))),
	}
	for _, id := range rm.ratioNodes {
		rows = append(rows, summaryIndentedRow(2, rm.nodeName(id), fmt.Sprintf("was %d%%", rm.ratios.For(id))))
	}
	return rows
}

// resetSummaryRows lists every link the clear covers, each beside the relay it
// runs against, because that relay is the node the deletion is aimed at.
func (rm *relayManager) resetSummaryRows() []summaryLine {
	ids := rm.selectedLandingIDs()
	rows := []summaryLine{
		summaryRow("Clearing", "Relay latency history (Relay)"),
		summaryRow("Links", strconv.Itoa(len(ids))),
	}
	for _, id := range ids {
		link, _ := relaylinks.Find(rm.links, id)
		rows = append(rows, summaryIndentedRow(2, rm.nodeName(id), "via "+rm.nodeName(link.RelayID)))
	}
	return append(rows,
		summaryBlank(),
		summaryText("Deletes each picked link's recorded probes on the relay that carries it. Probing continues, so the chart refills from now on. The forwarding is untouched, and no other link or carrier probe is affected. This cannot be undone."),
	)
}

func (rm *relayManager) footerHints() []operationHint {
	switch rm.phase {
	case relayPhaseMenu:
		return actionFooterHints("Select")
	case relayPhaseLanding:
		if rm.pickerIsMulti() {
			return multiSelectBackFooterHints("Continue")
		}
		return actionBackFooterHints("Continue")
	case relayPhaseRelay:
		return actionBackFooterHints("Continue")
	case relayPhaseRatio:
		return rm.form.footerHints()
	case relayPhaseConfirm:
		return applyFooterHints("Apply")
	case relayPhaseRunning:
		return runningFooterHints(rm.runComplete)
	case relayPhaseDone:
		return doneFooterHints(rm.runErr != nil)
	default:
		return nil
	}
}
