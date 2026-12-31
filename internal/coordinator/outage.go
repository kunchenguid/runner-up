package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Experimental. While GitHub reports an outage of Actions or Git Operations,
// every job GitHub offers waits at GitHub and every runner it would have
// started stays unregistered, which setups that opt in want over jobs that
// fail at their first git clone (config.Config.HoldWhileGitHubDown). The
// coordinator reads GitHub's public status page once a minute, with no
// sign-in. While either component reads partial_outage or major_outage, no
// job is acquired and no runner registered, as while GitHub refuses a start
// (refused.go); running jobs and borrows carry on, and no place rests. A read
// that fails holds nothing: an unreadable status page must not stop a setup
// from running jobs.

const (
	// StatusURL is GitHub's status page, as Atlassian Statuspage serves it.
	StatusURL = "https://www.githubstatus.com/api/v2/components.json"
	// outageReadEvery is how often the status page is read.
	outageReadEvery = time.Minute
	// outageReadBudget is how long one placement pass waits for the page.
	outageReadBudget = 10 * time.Second
)

// outageComponents are the components of GitHub's status page whose outage
// holds starts: a job needs Actions to be offered and Git Operations to check
// out its code.
var outageComponents = []string{"Actions", "Git Operations"}

// OutageReading is the latest reading of GitHub's status, kept in the state
// file so runner-up status can say why no job starts.
type OutageReading struct {
	// At is when the page was read.
	At time.Time `json:"at"`
	// Down says a component of outageComponents reported an outage then.
	Down bool `json:"down,omitempty"`
	// Since is when the coordinator first read the outage in a row of them.
	Since time.Time `json:"since,omitempty"`
	// Components names each component in outage, with its status.
	Components []string `json:"components,omitempty"`
	// Err says why the page could not be read; starts are not held then.
	Err string `json:"err,omitempty"`
}

// PlainErr is a plain summary of Err for machine-readable output, without
// network error text or addresses, or "" when Err is empty.
func (r OutageReading) PlainErr() string {
	if r.Err == "" {
		return ""
	}
	return "status page unread"
}

// statusReader reads GitHub's status.
type statusReader func(ctx context.Context) ([]string, error)

// ReadGitHubStatus reads the status page at url and returns each component
// of outageComponents that reports an outage, as "Actions major_outage".
func ReadGitHubStatus(client *http.Client, url string) statusReader {
	return func(ctx context.Context) ([]string, error) {
		ctx, cancel := context.WithTimeout(ctx, outageReadBudget)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GitHub's status page answered %s", resp.Status)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, err
		}
		return outagesIn(b)
	}
}

// outagesIn reads a components.json answer. It fails when the answer names
// none of outageComponents, since then it says nothing about an outage.
func outagesIn(b []byte) ([]string, error) {
	var page struct {
		Components []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"components"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		return nil, fmt.Errorf("unreadable status page: %w", err)
	}
	var down []string
	seen := false
	for _, name := range outageComponents {
		for _, c := range page.Components {
			if c.Name != name {
				continue
			}
			seen = true
			if c.Status == "partial_outage" || c.Status == "major_outage" {
				down = append(down, c.Name+" "+c.Status)
			}
		}
	}
	if !seen {
		return nil, fmt.Errorf("the status page lists none of %s", strings.Join(outageComponents, " and "))
	}
	return down, nil
}

// startsHeldLocked says whether starts are held at now, because GitHub
// refused one (refused.go) or reports an outage.
func (s *Service) startsHeldLocked(now time.Time) bool {
	return s.startsRefusedLocked(now) || s.Outage.Down
}

// refreshOutage reads GitHub's status at most every outageReadEvery while the
// setup holds starts for an outage, outside the queue lock, and logs when the
// hold starts and ends. A setup that no longer holds ends the hold at once.
func (s *Service) refreshOutage(ctx context.Context) {
	s.mu.Lock()
	if !s.Cfg.HoldWhileGitHubDown {
		s.endOutageLocked("the setup no longer holds starts for an outage")
		s.Outage = OutageReading{}
		s.mu.Unlock()
		return
	}
	now, reader, last := s.now(), s.StatusReader, s.Outage
	s.mu.Unlock()
	if reader == nil || now.Sub(last.At) < outageReadEvery {
		return
	}
	down, err := reader(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.Cfg.HoldWhileGitHubDown {
		return
	}
	read := OutageReading{At: now}
	switch {
	case err != nil:
		read.Err = err.Error()
		if read.Err != last.Err {
			s.Log.Warn("could not read GitHub's status; no start is held for an outage until a reading succeeds", "err", err)
		}
		s.endOutageLocked("GitHub's status could not be read")
	case len(down) > 0:
		read.Down, read.Components, read.Since = true, down, now
		if last.Down {
			read.Since = last.Since
		} else {
			s.Log.Warn("GitHub reports an outage; no job is acquired and no runner registered until it ends; running jobs carry on",
				"components", strings.Join(down, ", "))
		}
	default:
		if last.Err != "" {
			s.Log.Info("GitHub's status reads again")
		}
		s.endOutageLocked("GitHub reports no outage")
	}
	s.Outage = read
	s.saveLocked()
}

// endOutageLocked logs the end of a hold that is on, with why.
func (s *Service) endOutageLocked(why string) {
	if s.Outage.Down {
		s.Log.Info("the hold for GitHub's outage ends; jobs start again", "why", why, "held", s.now().Sub(s.Outage.Since).Round(time.Second).String())
	}
}
