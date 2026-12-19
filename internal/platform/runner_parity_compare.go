package platform

import (
	"sort"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/executor"
	"github.com/q32llc/spotci/internal/fleet"
)

type parityRegistration struct {
	ref      RunnerReference
	workerID string
	pending  bool
	retiring bool
}

func compareRunnerParity(cfg Config, st state, vm, containers *Observation, groups map[int64][]githubRunner, now time.Time) (contract.RunnerParitySnapshot, bool) {
	p := contract.RunnerParitySnapshot{
		ObservedAt: now, WorkerProvider: cfg.workerProvider(), VMInventory: "unavailable",
		ContainerInventory: "disabled", DurableWorkers: len(st.Workers), LogicalSlots: len(st.ContainerRegistrations),
		PendingVMRequests: len(st.Requests) + pendingWarmCount(&st),
		Groups:            []contract.RunnerParityGroup{}, Issues: []contract.RunnerParityIssue{},
	}
	issue := func(kind string, ref RunnerReference, workerID string) {
		p.Issues = append(p.Issues, contract.RunnerParityIssue{Kind: kind, GroupID: ref.GroupID, RunnerID: ref.ID, RunnerName: ref.Name, WorkerID: workerID})
		p.IssueCount++
	}
	complete := vm != nil
	refs := map[int64][]parityRegistration{}
	add := func(r parityRegistration) {
		if r.retiring {
			p.RetiringRegistrations++
		} else if r.pending || r.ref.ID <= 0 {
			p.PendingRegistrations++
		}
		if r.ref.ID > 0 || r.ref.Name != "" {
			refs[r.ref.GroupID] = append(refs[r.ref.GroupID], r)
		}
	}
	physical := map[string]Instance{}
	if vm != nil {
		p.VMInventory = "complete"
		p.PhysicalTarget = &vm.Target
		pending, retiring := 0, 0
		for _, m := range vm.Instances {
			if m.Action == fleet.ActionRetiring {
				retiring++
			} else if m.ID == "" || !m.Settled() {
				pending++
			}
			if m.ID == "" {
				if !m.CapacityExhausted {
					complete = false
					p.VMInventory = "partial"
				}
				continue
			}
			if _, exists := physical[m.ID]; exists {
				issue("duplicate_provider_identity", RunnerReference{}, m.ID)
				complete = false
				p.VMInventory = "partial"
			}
			physical[m.ID] = m
		}
		count := len(physical)
		p.PhysicalWorkers, p.PendingPhysical, p.RetiringPhysical = &count, &pending, &retiring
	}
	for _, w := range st.Workers {
		// Empty RunnerName is normal before a claim has started.
		ref := w.runnerReference(cfg.RunnerGroupID)
		retiring := w.Phase == "retire" || w.Phase == "lost" || w.Phase == "retired"
		pending := w.Phase != "registered" && w.Assigned == 0
		add(parityRegistration{ref: ref, workerID: w.InstanceID, pending: pending, retiring: retiring})
		if p.VMInventory == "complete" {
			m, exists := physical[w.InstanceID]
			if !exists && !retiring {
				issue("worker_absent", ref, w.InstanceID)
			}
			if exists && (m.Name != w.Name || m.EffectiveGeneration() != max(int64(1), w.Generation)) {
				issue("worker_identity_mismatch", ref, w.InstanceID)
			}
		}
		if !pending && !retiring && (ref.ID <= 0 || ref.Name == "") {
			complete = false
		}
	}
	unclaimed := 0
	for id, m := range physical {
		if _, exists := st.Workers[id]; !exists {
			unclaimed++
			if p.VMInventory == "complete" && m.Settled() && p.PendingVMRequests == 0 {
				issue("untracked_worker", RunnerReference{}, id)
			}
		}
	}
	if vm != nil {
		p.UnclaimedWorkers = &unclaimed
	}
	hostIDs := map[string]bool{}
	if cfg.Containers.Enabled {
		p.ContainerInventory = "unavailable"
		if containers != nil {
			p.ContainerInventory = "complete"
			for _, m := range containers.Instances {
				if m.ID == "" {
					if !m.CapacityExhausted {
						complete = false
						p.ContainerInventory = "partial"
					}
					continue
				}
				if hostIDs[m.ID] {
					issue("duplicate_container_host_identity", RunnerReference{}, m.ID)
					complete = false
					p.ContainerInventory = "partial"
				}
				hostIDs[m.ID] = true
			}
			count := len(hostIDs)
			p.ContainerHosts = &count
		} else {
			complete = false
			if cfg.Containers.ManagedPool == nil {
				p.ContainerInventory = "externally_managed"
			}
		}
	}
	for key, registration := range st.ContainerRegistrations {
		ref := registration.runnerReference(cfg.Containers.RunnerGroupID)
		slot := st.ContainerLedger.Slots[key]
		retiring := registration.StopOperation != "" || slot.Phase == executor.Stopping || slot.Phase == executor.Stopped || slot.Phase == executor.Done
		add(parityRegistration{ref: ref, workerID: registration.Identity.HostID, pending: !registration.Registered, retiring: retiring})
		if p.ContainerInventory == "complete" && !hostIDs[registration.Identity.HostID] && !retiring {
			issue("container_host_absent", ref, registration.Identity.HostID)
		}
		if registration.Registered && !retiring && (ref.ID <= 0 || ref.Name == "") {
			complete = false
		}
	}
	for _, id := range parityGroupIDs(cfg) {
		runners, available := groups[id]
		group := contract.RunnerParityGroup{ID: id, Inventory: "unavailable", Durable: len(refs[id])}
		if available {
			group.Inventory = "complete"
			count, exact, offline, busy := len(runners), 0, 0, 0
			knownStatus, knownBusy := true, true
			byID := map[int64]githubRunner{}
			byName := map[string]int{}
			matched := map[int64]bool{}
			pendingNames := map[string]bool{}
			durableNames := map[string]bool{}
			durableIDs := map[int64]bool{}
			for _, item := range runners {
				byID[item.ID] = item
				byName[item.Name]++
				switch item.Status {
				case "offline":
					offline++
				case "online":
				default:
					knownStatus = false
				}
				if item.Busy == nil {
					knownBusy = false
				} else if *item.Busy {
					busy++
				}
			}
			for _, r := range refs[id] {
				if (r.ref.ID > 0 && durableIDs[r.ref.ID]) || (r.ref.Name != "" && durableNames[r.ref.Name]) {
					issue("duplicate_durable_registration", r.ref, r.workerID)
				}
				durableIDs[r.ref.ID] = true
				durableNames[r.ref.Name] = true
				if r.ref.ID <= 0 {
					if r.ref.Name != "" {
						pendingNames[r.ref.Name] = true
						if byName[r.ref.Name] > 0 {
							complete = false
						}
					}
					continue
				}
				item, exists := byID[r.ref.ID]
				if exists && item.Name == r.ref.Name {
					if !matched[item.ID] {
						exact++
					}
					matched[item.ID] = true
				} else if exists || byName[r.ref.Name] > 0 {
					issue("runner_identity_mismatch", r.ref, r.workerID)
				} else if !r.pending && !r.retiring {
					issue("runner_missing", r.ref, r.workerID)
				}
			}
			for _, item := range runners {
				ref := RunnerReference{GroupID: id, ID: item.ID, Name: item.Name}
				if byName[item.Name] > 1 {
					issue("duplicate_github_name", ref, "")
				}
				if !matched[item.ID] && !pendingNames[item.Name] {
					issue("untracked_github_runner", ref, "")
				}
			}
			group.Actual, group.ExactMatches = &count, &exact
			if knownStatus {
				group.Offline = &offline
			}
			if knownBusy {
				group.Busy = &busy
			}
		} else {
			complete = false
		}
		delete(refs, id)
		p.Groups = append(p.Groups, group)
	}
	// Historical registrations may reference another group. Do not inspect
	// outside the configured scope or claim parity for them.
	for id, registrations := range refs {
		complete = false
		p.Groups = append(p.Groups, contract.RunnerParityGroup{ID: id, Inventory: "outside_configured_scope", Durable: len(registrations)})
	}
	sort.Slice(p.Groups, func(i, j int) bool { return p.Groups[i].ID < p.Groups[j].ID })
	sort.Slice(p.Issues, func(i, j int) bool {
		a, b := p.Issues[i], p.Issues[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.GroupID != b.GroupID {
			return a.GroupID < b.GroupID
		}
		if a.RunnerID != b.RunnerID {
			return a.RunnerID < b.RunnerID
		}
		if a.RunnerName != b.RunnerName {
			return a.RunnerName < b.RunnerName
		}
		return a.WorkerID < b.WorkerID
	})
	p.Issues = p.Issues[:min(len(p.Issues), parityIssueLimit)]
	return p, complete
}
