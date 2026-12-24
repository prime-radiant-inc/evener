package gate

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"time"
)

// recordedLine is the line a record job ends its log with, after the time
// GitHub puts before each line.
var recordedLine = regexp.MustCompile(`(?m)^(?:\S+ )?` + linePrefix + `(\{.*\})\r?$`)

// tally counts what became of the shadow gate in the runs one event started.
type tally struct {
	// Runs are the runs that had the shadow gate's jobs and have ended.
	Runs int `json:"runs"`
	// Unrecorded are those without a record, and Cancelled those of them that
	// were cancelled, as a pull request's run is by a newer push.
	Unrecorded int `json:"unrecorded"`
	Cancelled  int `json:"cancelled"`
	// NoJobs counts the runs that ended before any job began, and Unread those
	// whose jobs or record GitHub did not hand over whole. Neither is in Runs.
	NoJobs int `json:"no_jobs"`
	Unread int `json:"unread"`
	// Refused counts the records in which nothing was judged, by reason.
	Refused map[string]int `json:"refused"`
	// Checks were judged. The rest count what became of them.
	Checks       int   `json:"checks"`
	Reused       int   `json:"reused"`
	Waited       int   `json:"waited"`
	Disputed     int   `json:"disputed"`
	Missed       int   `json:"missed"`
	Unresolved   int   `json:"unresolved"`
	Contradicted int   `json:"contradicted"`
	Unknown      int   `json:"unknown"`
	Seconds      int64 `json:"seconds"`
	SecondsSaved int64 `json:"seconds_saved"`
	// MostRequests is the most one job asked of GitHub.
	MostRequests int64 `json:"most_requests"`
}

func (t *tally) add(s shadow) {
	t.MostRequests = max(t.MostRequests, s.Judge.Requests, s.Record.Requests)
	if !s.Judged || s.Refused != "" {
		reason := s.Refused
		if !s.Judged {
			reason = "no-verdict"
		}
		t.Refused[reason]++
		return
	}
	count := func(n *int, is bool) {
		if is {
			*n++
		}
	}
	for _, c := range s.Checks {
		t.Checks++
		t.Seconds += c.Seconds
		if c.Decision == reused {
			t.SecondsSaved += c.Seconds
		}
		count(&t.Reused, c.Decision == reused)
		count(&t.Waited, c.Decision == waiting)
		count(&t.Disputed, c.Decision == disputed)
		count(&t.Missed, c.Missed)
		count(&t.Unresolved, c.Unresolved)
		count(&t.Contradicted, len(c.Contradicted) > 0)
		count(&t.Unknown, len(c.Unknown) > 0)
	}
}

// tallyCommand adds up the records of the runs that a period started, which it
// reads from the logs of their record jobs, two requests a run.
func tallyCommand(g github, from, to time.Time, report io.Writer) error {
	runs, err := g.runs(from, to)
	if err != nil {
		return err
	}
	runs = slices.DeleteFunc(runs, func(run apiRun) bool { return !run.isOwn(g.repository) || run.Status != "completed" })
	type account struct {
		run                    apiRun
		noJobs, unread, judged bool
		records                []shadow
	}
	accounts, err := inParallel(runs, func(run apiRun) (account, error) {
		found := account{run: run}
		jobs, err := g.jobs(run)
		found.noJobs = len(jobs) == 0
		found.judged = slices.ContainsFunc(jobs, func(j apiJob) bool { return j.Name == judgeJob })
		// An attempt that kept the verdict of the one before records it again.
		byVerdict := map[int]shadow{}
		for _, j := range jobs {
			if j.Name != recordJob || j.Conclusion != "success" || err != nil {
				continue
			}
			var log []byte
			log, err = g.get(fmt.Sprintf("actions/jobs/%d/logs", j.ID))
			if line := recordedLine.FindSubmatch(log); line != nil {
				var s shadow
				err = json.Unmarshal(line[1], &s)
				byVerdict[s.VerdictAttempt] = s
			}
		}
		found.records = slices.Collect(maps.Values(byVerdict))
		if err != nil && reasonOf(err) != rateLimited {
			found.unread, err = true, nil
		}
		return found, err
	})
	if err != nil {
		return err
	}
	byEvent := map[string]*tally{}
	for _, o := range accounts {
		if !o.judged && !o.noJobs && !o.unread {
			continue
		}
		t := byEvent[o.run.Event]
		if t == nil {
			t = &tally{Refused: map[string]int{}}
			byEvent[o.run.Event] = t
		}
		if o.unread {
			t.Unread++
			continue
		}
		if o.noJobs {
			t.NoJobs++
			continue
		}
		t.Runs++
		if len(o.records) == 0 {
			t.Unrecorded++
			if o.run.Conclusion == "cancelled" {
				t.Cancelled++
			}
		}
		for _, s := range o.records {
			t.add(s)
		}
	}
	line, err := json.MarshalIndent(byEvent, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(report, "%s\n", line)
	return err
}
