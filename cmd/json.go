package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/coordinator"
)

type statusOutput struct {
	StateAvailable bool                `json:"stateAvailable"`
	Places         []statusPlace       `json:"places"`
	Hold           *statusHold         `json:"hold,omitempty"`
	Drains         []statusDrain       `json:"drains"`
	Waiting        []statusWaiting     `json:"waiting"`
	DiskStopped    []statusDiskStopped `json:"diskStopped"`
	Starting       []statusStarting    `json:"starting"`
}

type statusPlace struct {
	ID           string          `json:"id"`
	Machine      string          `json:"machine"`
	Provider     string          `json:"provider"`
	Cores        int             `json:"cores"`
	MemoryMB     int             `json:"memoryMB"`
	State        string          `json:"state"`
	Reason       string          `json:"reason,omitempty"`
	TextReason   string          `json:"-"`
	AllowedPools []string        `json:"allowedPools,omitempty"`
	DrainedFor   string          `json:"drainedFor,omitempty"`
	Since        time.Time       `json:"since,omitzero"`
	FailedStarts int             `json:"failedStarts,omitempty"`
	Until        time.Time       `json:"until,omitzero"`
	Job          *statusPlaceJob `json:"job,omitempty"`
}

type statusPlaceJob struct {
	Kind    string    `json:"kind"`
	Repo    string    `json:"repo,omitempty"`
	Name    string    `json:"name"`
	Started *bool     `json:"started,omitempty"`
	Since   time.Time `json:"since,omitzero"`
}

type statusHold struct {
	Active     bool      `json:"active"`
	Components []string  `json:"components"`
	Since      time.Time `json:"since,omitzero"`
	Error      string    `json:"error,omitempty"`
	TextError  string    `json:"-"`
}

type statusDrain struct {
	Label  string    `json:"label"`
	Places []string  `json:"places"`
	Jobs   []string  `json:"jobs"`
	Repo   string    `json:"repo,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	Phase  string    `json:"phase"`
	Detail string    `json:"detail,omitempty"`
}

type statusWaiting struct {
	Kind  string    `json:"kind"`
	Repo  string    `json:"repo,omitempty"`
	Pool  string    `json:"pool"`
	Name  string    `json:"name"`
	Since time.Time `json:"since,omitzero"`
}

type statusDiskStopped struct {
	Repo          string    `json:"repo"`
	Job           string    `json:"job"`
	Place         string    `json:"place"`
	At            time.Time `json:"at,omitzero"`
	FreeMB        int       `json:"freeMB"`
	LineMB        int       `json:"lineMB"`
	WrittenMB     int       `json:"writtenMB"`
	WorkflowRunID int64     `json:"workflowRunId,omitempty"`
}

type statusStarting struct {
	Repo  string `json:"repo"`
	Pool  string `json:"pool"`
	Name  string `json:"name"`
	Place string `json:"place"`
}

type usageOutput struct {
	Pools []usagePool `json:"pools"`
}

type usagePool struct {
	Pool           string        `json:"pool"`
	ConfiguredSize *usageShare   `json:"configuredSize"`
	Records        []usageRecord `json:"records"`
}

type usageShare struct {
	Cores    int `json:"cores"`
	MemoryMB int `json:"memoryMB"`
}

type usageRecord struct {
	StartedAt   time.Time    `json:"startedAt,omitzero"`
	Machine     string       `json:"machine"`
	Provider    string       `json:"provider"`
	Reservation usageShare   `json:"reservation"`
	Usage       *usageSample `json:"usage"`
}

type usageSample struct {
	Scope              string   `json:"scope"`
	PeakCores          *float64 `json:"peakCores"`
	TextPeakCores      *float64 `json:"-"`
	PeakMemoryMB       *float64 `json:"peakMemoryMB"`
	Samples            int      `json:"samples"`
	Seconds            float64  `json:"seconds"`
	Incomplete         bool     `json:"incomplete"`
	ReadAboveGuestSize bool     `json:"readAboveGuestSize,omitempty"`
}

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func writeJSON(w, errw io.Writer, v any) int {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintln(errw, err)
		return 1
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		fmt.Fprintln(errw, err)
		return 1
	}
	return 0
}

func buildStatus(cfg *config.Config) statusOutput {
	// A file that fails to decode halfway, or holds null, counts as missing.
	var st coordinator.SavedState
	var read *coordinator.SavedState
	saved := config.ReadJSON(filepath.Join(cfg.StateDir, "state.json"), &read) == nil && read != nil
	if saved {
		st = *read
	}
	// Restore machine readings and departed places, whose live runners still
	// reserve room even though the setup no longer lists their places.
	svc := coordinator.NewStatusService(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), st)
	drains := coordinator.Drains(cfg)
	drainedFor := map[string]string{}
	for _, d := range slices.Backward(drains) {
		if d.Phase != coordinator.DrainDone {
			for _, id := range d.Places {
				drainedFor[id] = d.Label
			}
		}
	}
	out := statusOutput{
		StateAvailable: saved,
		Places:         make([]statusPlace, 0, len(cfg.Places())),
		Drains:         make([]statusDrain, 0, len(drains)),
		Waiting:        []statusWaiting{},
		DiskStopped:    []statusDiskStopped{},
		Starting:       []statusStarting{},
	}
	for _, p := range cfg.Places() {
		busy, why, plainWhy := svc.PlaceBusyStatus(p)
		if len(p.Pools) > 0 {
			busy, why, plainWhy = svc.PlaceBusyStatusFor(p, p.Pools[0])
		}
		if busy {
			for _, pool := range p.Pools {
				if occupied, _ := svc.PlaceBusyFor(p, pool); !occupied {
					busy, why, plainWhy = false, "", ""
					break
				}
			}
		}
		pools, checkWhy := svc.CheckedPools(p)
		checkResting, checkNarrowed := svc.CheckStatus(p)
		checkPlainResting, checkPlainNarrowed := svc.CheckStatusPlain(p)
		cores, memoryMB := p.Cores, p.MemoryMB
		if why.Runs() {
			sh := svc.Reservation(p)
			cores, memoryMB = sh.Cores, sh.MemoryMB
		}
		sp := statusPlace{
			ID:       p.ID,
			Machine:  p.Machine,
			Provider: p.Provider,
			Cores:    cores,
			MemoryMB: memoryMB,
			State:    "free",
		}
		// A machine that does not answer is not read, so its check says
		// nothing new.
		if _, down := st.Unreachable[p.Machine]; len(pools) == 0 && !why.Runs() && !down {
			sp.State = "resting"
			sp.Reason = checkPlainResting
			sp.TextReason = checkResting
		} else if busy {
			sp.State = "busy"
			sp.Reason = plainWhy
			sp.TextReason = string(why)
		} else if since, ok := st.Unreachable[p.Machine]; ok {
			sp.State = "resting"
			sp.Reason = "agent unreachable"
			sp.TextReason = sp.Reason
			sp.Since = since.UTC()
		} else if r, ok := st.FailedStarts[p.ID]; ok && time.Now().Before(r.Until) {
			sp.State = "resting"
			sp.Reason = r.FailedStarts() + " in a row"
			sp.TextReason = sp.Reason
			sp.FailedStarts = r.Failures
			sp.Until = r.Until.UTC()
		} else if label, ok := drainedFor[p.ID]; ok {
			sp.State = "drained"
			sp.DrainedFor = label
		} else if checkWhy != "" {
			sp.AllowedPools = nonNilStrings(pools)
			sp.Reason = checkPlainNarrowed
			sp.TextReason = checkNarrowed
		}
		var run coordinator.PlaceRun
		if why.Runs() && config.ReadJSON(filepath.Join(cfg.PlaceDir(p.ID), "place.json"), &run) == nil {
			if run.BorrowID != "" {
				sp.Job = &statusPlaceJob{
					Kind:  "borrow",
					Name:  run.JobName,
					Since: run.LaunchedAt.UTC(),
				}
			} else {
				started := run.Started
				sp.Job = &statusPlaceJob{
					Kind:    "job",
					Repo:    run.Repo,
					Name:    run.JobName,
					Started: &started,
				}
			}
		}
		out.Places = append(out.Places, sp)
	}
	if cfg.HoldWhileGitHubDown && svc.Outage.Down {
		out.Hold = &statusHold{
			Active:     true,
			Components: nonNilStrings(svc.Outage.Components),
			Since:      svc.Outage.Since.UTC(),
		}
	} else if cfg.HoldWhileGitHubDown && svc.Outage.Err != "" {
		out.Hold = &statusHold{
			Active:     false,
			Components: []string{},
			Error:      svc.Outage.PlainErr(),
			TextError:  svc.Outage.Err,
		}
	}
	for _, d := range drains {
		phase := "waiting"
		if d.Phase != "" {
			phase = string(d.Phase)
		}
		out.Drains = append(out.Drains, statusDrain{
			Label:  d.Label,
			Places: nonNilStrings(d.Places),
			Jobs:   nonNilStrings(d.Jobs),
			Repo:   d.Repo,
			Since:  d.Queued.UTC(),
			Phase:  phase,
			Detail: d.Detail,
		})
	}
	if saved {
		for _, j := range st.Waiting {
			if j.BorrowID != "" {
				out.Waiting = append(out.Waiting, statusWaiting{
					Kind:  "borrow",
					Pool:  j.Pool,
					Name:  j.Name,
					Since: j.QueueTime.UTC(),
				})
				continue
			}
			out.Waiting = append(out.Waiting, statusWaiting{
				Kind:  "job",
				Repo:  j.Repo,
				Pool:  j.Pool,
				Name:  j.Name,
				Since: j.QueueTime.UTC(),
			})
		}
		for _, d := range st.DiskStopped {
			out.DiskStopped = append(out.DiskStopped, statusDiskStopped{
				Repo:          d.Repo,
				Job:           d.Job,
				Place:         d.Place,
				At:            d.At.UTC(),
				FreeMB:        d.FreeMB,
				LineMB:        d.LineMB,
				WrittenMB:     d.WrittenMB,
				WorkflowRunID: d.WorkflowRunID,
			})
		}
		for _, a := range st.Acquired {
			out.Starting = append(out.Starting, statusStarting{
				Repo:  a.Job.Repo,
				Pool:  a.Job.Pool,
				Name:  a.Job.Name,
				Place: a.Place,
			})
		}
	}
	return out
}

func statusJSON(cfg *config.Config, w, errw io.Writer) int {
	return writeJSON(w, errw, buildStatus(cfg))
}

func buildUsage(cfg *config.Config) (usageOutput, error) {
	records, err := coordinator.ReadUsage(cfg)
	if err != nil {
		return usageOutput{}, err
	}
	out := usageOutput{Pools: make([]usagePool, 0, len(cfg.Pools))}
	for _, p := range cfg.Pools {
		up := usagePool{
			Pool:    p.Label,
			Records: []usageRecord{},
		}
		if p.Cores > 0 {
			up.ConfiguredSize = &usageShare{Cores: p.Cores, MemoryMB: p.MemoryMB}
		}
		for _, r := range records {
			if r.Pool != p.Label {
				continue
			}
			rec := usageRecord{
				StartedAt:   r.StartedAt.UTC(),
				Machine:     r.Machine,
				Provider:    r.Provider,
				Reservation: usageShare{Cores: r.Reservation.Cores, MemoryMB: r.Reservation.MemoryMB},
			}
			if r.Usage != nil {
				u := r.Usage
				coresVal, memVal := u.PeakCores, u.PeakMemoryMB
				coresPtr, textCoresPtr, memPtr := &coresVal, &coresVal, &memVal
				above := false
				// tart sizes a guest to its reservation, so a guest cannot use
				// more; a reading above it is not a measurement of the guest.
				if u.Scope == "guest" {
					if c := r.Reservation.Cores; c > 0 && u.PeakCores > float64(c) {
						coresPtr, textCoresPtr, above = nil, nil, true
					}
					if m := r.Reservation.MemoryMB; m > 0 && u.PeakMemoryMB > float64(m) {
						memPtr, above = nil, true
					}
				}
				// process-group computes CPU from consecutive samples, so fewer
				// than 2 samples never measured cores; JSON reports null while
				// text keeps 0.00 cores.
				if u.Scope == "process-group" && u.Samples < 2 {
					coresPtr = nil
				}
				rec.Usage = &usageSample{
					Scope:              u.Scope,
					PeakCores:          coresPtr,
					TextPeakCores:      textCoresPtr,
					PeakMemoryMB:       memPtr,
					Samples:            u.Samples,
					Seconds:            u.Seconds,
					Incomplete:         u.Incomplete,
					ReadAboveGuestSize: above,
				}
			}
			up.Records = append(up.Records, rec)
		}
		out.Pools = append(out.Pools, up)
	}
	return out, nil
}

func usageReportJSON(cfg *config.Config, w, errw io.Writer) int {
	out, err := buildUsage(cfg)
	if err != nil {
		fmt.Fprintln(errw, "could not read resource readings:", err)
		return 1
	}
	return writeJSON(w, errw, out)
}
