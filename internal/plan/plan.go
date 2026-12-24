// Package plan orders waiting jobs by the configured rules.
package plan

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kunchenguid/runner-up/internal/config"
)

// Job is waiting work: a job offered or assigned by a scale set, or a local borrow.
type Job struct {
	// BorrowID identifies a local borrow; it competes with jobs but takes only tart places.
	BorrowID string `json:"borrowId,omitempty"`
	// Target is the repository or organization whose scale set has the job;
	// Repo is the repository the job belongs to, the same for a repository's
	// scale set.
	Target    string    `json:"target"`
	Pool      string    `json:"pool"`
	Repo      string    `json:"repo"`
	RequestID int64     `json:"requestId,omitempty"`
	QueueTime time.Time `json:"queueTime"`
	Name      string    `json:"name"`
	Workflow  string    `json:"workflow"`
	RunID     int64     `json:"runId"`
	SeenAt    time.Time `json:"seenAt"`
	// Assigned: GitHub assigned the job to its scale set itself, so there is
	// nothing to acquire; any runner the set starts may take it.
	Assigned bool `json:"assigned,omitempty"`
	// TakenBack: GitHub took the job's assignment back, no runner having
	// reached it, and has not assigned it again yet. Until it does, no runner
	// the set starts would get it.
	TakenBack bool `json:"takenBack,omitempty"`
	// JobID names GitHub's latest offer or assignment of the job: each
	// assignment has a new one, and a take-back names the one it takes back.
	JobID string `json:"jobId,omitempty"`
	// HeardAt is when GitHub last sent anything about the job: an offer, an
	// assignment or a take-back. GitHub takes an assigned job no runner took
	// back after five minutes, so a job GitHub has long stopped mentioning
	// may belong to a run it has closed.
	HeardAt time.Time `json:"heardAt,omitempty"`

	// Filled in before planning, never saved.
	// Size is the pool's size, or zero to use each place's own size.
	Size config.Share `json:"-"`
	// DiskMB is the free disk the pool's jobs need (config.Pool.DiskMB).
	DiskMB int `json:"-"`
	// Estimate is a borrow's declared duration, or a job's last successful wall
	// time from runner assignment to finish; zero for a job with no successful run.
	Estimate time.Duration `json:"-"`
	// RunWorkflow is the top-level workflow path read from the run's metadata.
	RunWorkflow string `json:"-"`
	// Labels are the labels of the open pull request the job's ref belongs to.
	Labels map[string]bool `json:"-"`
	// Drain is the drain whose places the job may take, or "" for places no
	// drain holds (internal/coordinator, drain.go).
	Drain string `json:"-"`
}

// A job GitHub offers (JobAvailable) is named by its runner request. A job it
// assigns to the scale set itself (JobAssigned) comes with request 0, and with
// a new job id each time it assigns the job again, so it is named by its
// workflow run and name, which every assignment of it shares.
func RequestKey(target, pool string, requestID int64) string {
	return fmt.Sprintf("%s|%s|%d", target, pool, requestID)
}

func RunKey(target, pool string, runID int64, name string) string {
	return fmt.Sprintf("%s|%s|run %d|%s", target, pool, runID, name)
}

func (j Job) Key() string {
	if j.BorrowID != "" {
		return "borrow|" + j.BorrowID
	}
	if j.RequestID != 0 {
		return RequestKey(j.Target, j.Pool, j.RequestID)
	}
	return RunKey(j.Target, j.Pool, j.RunID, j.Name)
}

// WorkflowPath drops the branch or tag from a workflow ref, so a successful
// run teaches every branch's runs.
func WorkflowPath(ref string) string {
	p, _, _ := strings.Cut(ref, "@")
	return p
}

// TimingKey scopes a learned estimate by repository, pool, workflow file and
// the job's full display name, matrix values included.
func (j Job) TimingKey() string {
	return j.Repo + "|" + j.Pool + "|" + WorkflowPath(j.Workflow) + "|" + j.Name
}

// PlaceView is what the planner needs to know about a place right now.
type PlaceView struct {
	config.Place
	Busy bool
	// Drain is the drain holding the place: it takes only the jobs whose
	// Drain matches.
	Drain string
}

func (v PlaceView) share() config.Share { return config.Share{Cores: v.Cores, MemoryMB: v.MemoryMB} }

// Headroom is what a counted machine's places may still reserve right now:
// its budget less the shares of places with held locks. A machine that counts
// no memory has Memory false. On a machine whose free disk counts, Disk is
// true and DiskMB is the free disk its new jobs may still need; below zero,
// as under its floor, not even a job that needs none fits.
type Headroom struct {
	Cores, MemoryMB int
	Memory          bool
	DiskMB          int
	Disk            bool
}

func (h Headroom) fits(sh config.Share, diskMB int) bool {
	return sh.Cores <= h.Cores && (!h.Memory || sh.MemoryMB <= h.MemoryMB) && (!h.Disk || diskMB <= h.DiskMB)
}

func (h Headroom) less(sh config.Share, diskMB int) Headroom {
	h.Cores -= sh.Cores
	h.MemoryMB -= sh.MemoryMB
	h.DiskMB -= diskMB
	return h
}

type Assignment struct {
	Job   Job
	Place config.Place
}

// Rank orders waiting jobs by the order rules (rules.go); first-in, first-out
// breaks every tie.
func Rank(waiting []Job, rules []Rule, now time.Time) []Job {
	jobs := append([]Job(nil), waiting...)
	sort.SliceStable(jobs, func(a, b int) bool { return before(jobs[a], jobs[b], rules, now) })
	return jobs
}

func fifo(a, b Job) bool {
	if !a.QueueTime.Equal(b.QueueTime) {
		return a.QueueTime.Before(b.QueueTime)
	}
	return a.Key() < b.Key()
}

// Plan gives free places to waiting jobs. Jobs are taken in rank order; each
// takes a free place serving its pool whose job size, and the free disk its
// pool needs, fit what its machine has left, preferring the lowest priority
// level (config.Place.Level), then the least-busy machine, then the order
// places are listed in. When a job waits only for room, it keeps its size
// and its disk need on one eligible machine, chosen the same way. Later jobs
// use only the remainder; no running job is interrupted.
// Jobs without a free eligible place (or with an unavailable VM slot) hold
// nothing. Each machine keeps room for only its first such waiting job.
// A place a drain holds takes only the jobs that drain admits, and those jobs
// go first, so on a machine shared with other places they keep its room.
func Plan(waiting []Job, places []PlaceView, headroom map[string]Headroom, rules []Rule, now time.Time) []Assignment {
	jobs := Rank(waiting, rules, now)
	sort.SliceStable(jobs, func(a, b int) bool { return jobs[a].Drain != "" && jobs[b].Drain == "" })
	left := map[string]Headroom{}
	for m, h := range headroom {
		left[m] = h
	}
	busy := map[string]int{}
	var free []PlaceView
	for _, p := range places {
		if p.Busy {
			busy[p.Machine]++
		} else {
			free = append(free, p)
		}
	}
	var out []Assignment
	held := map[string]bool{}
	for _, j := range jobs {
		best, blocked := -1, -1
		size := func(p PlaceView) config.Share {
			if j.Size.Cores > 0 {
				return j.Size
			}
			return p.share()
		}
		// better says whether free[i] goes before free[than], if any.
		better := func(i, than int) bool {
			if than < 0 {
				return true
			}
			if a, b := free[i].Level, free[than].Level; a != b {
				return a < b
			}
			return busy[free[i].Machine] < busy[free[than].Machine]
		}
		for i, p := range free {
			if p.Drain != j.Drain || !slices.Contains(p.Pools, j.Pool) || j.BorrowID != "" && p.Provider != config.ProviderTart {
				continue
			}
			if h, ok := left[p.Machine]; ok && !h.fits(size(p), j.DiskMB) {
				if !held[p.Machine] && better(i, blocked) {
					blocked = i
				}
				continue
			}
			if better(i, best) {
				best = i
			}
		}
		if best < 0 {
			if blocked >= 0 {
				p := free[blocked]
				left[p.Machine] = left[p.Machine].less(size(p), j.DiskMB)
				held[p.Machine] = true
			}
			continue
		}
		p := free[best]
		sh := size(p)
		p.Cores, p.MemoryMB = sh.Cores, sh.MemoryMB
		free = append(free[:best:best], free[best+1:]...)
		busy[p.Machine]++
		if h, ok := left[p.Machine]; ok {
			left[p.Machine] = h.less(sh, j.DiskMB)
		}
		out = append(out, Assignment{Job: j, Place: p.Place})
	}
	return out
}
