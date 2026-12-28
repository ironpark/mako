package daemon

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// toolReportProgress is the agents' tool that tells how far a job is.
const toolReportProgress = "report_progress"

// maxProgressSteps is the most steps a job is told in.
const maxProgressSteps = 1000

// maxProgressMinutes is the longest a job is said to take yet: a week.
const maxProgressMinutes = 7 * 24 * 60

type reportProgressArgs struct {
	Done  int `json:"done" jsonschema:"Steps finished so far, 0 when starting. Never more than total."`
	Total int `json:"total" jsonschema:"Steps in the whole job, 1 to 1000. Use 100 to give done as a percentage."`
	// MinutesLeft is 0 when the agent gives no estimate.
	MinutesLeft      float64  `json:"minutes_left,omitempty" jsonschema:"Your best estimate of the minutes until the whole job is finished. Leave out only when you cannot tell."`
	PullRequests     []string `json:"pull_requests,omitempty" jsonschema:"Addresses of the GitHub pull requests you opened or took over for this work, as https://github.com/owner/repo/pull/1. Mako keeps them and follows whether they are merged, so once for each job that works on it is enough."`
	DropPullRequests []string `json:"drop_pull_requests,omitempty" jsonschema:"Addresses you gave in pull_requests by mistake, as with a mistyped name, or that are no longer of your work. Mako stops following them."`
	CanClose         bool     `json:"can_close,omitempty" jsonschema:"With done equal to total only: true when the user can delete this session, as nothing is unsaved, unpushed or waiting for an answer. Leave it out while a pull request of yours is open: mako tells by itself once it is merged."`
}

// UnmarshalJSON requires explicit non-null integer done and total fields so
// Code Mode calls with omitted, null, or NaN done cannot silently reset
// progress to 0.
func (a *reportProgressArgs) UnmarshalJSON(data []byte) error {
	var raw struct {
		Done  *int `json:"done"`
		Total *int `json:"total"`
		// Without an estimate, omitted or null, the pace tells.
		MinutesLeft      float64  `json:"minutes_left"`
		PullRequests     []string `json:"pull_requests"`
		DropPullRequests []string `json:"drop_pull_requests"`
		CanClose         bool     `json:"can_close"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	if raw.Done == nil {
		return errors.New("done is required")
	}
	if raw.Total == nil {
		return errors.New("total is required")
	}
	*a = reportProgressArgs{Done: *raw.Done, Total: *raw.Total, MinutesLeft: raw.MinutesLeft, PullRequests: raw.PullRequests, DropPullRequests: raw.DropPullRequests, CanClose: raw.CanClose}
	return nil
}

type reportProgressResult struct {
	Done  int `json:"done"`
	Total int `json:"total"`
}

// reportAgentProgress keeps how far the calling agent says its own job is.
func (d *Daemon) reportAgentProgress(peer *agentPeer, in reportProgressArgs) (reportProgressResult, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return reportProgressResult{}, err
	}
	if in.Total < 1 || in.Total > maxProgressSteps {
		return reportProgressResult{}, fmt.Errorf("total must be 1 to %d", maxProgressSteps)
	}
	if in.Done < 0 || in.Done > in.Total {
		return reportProgressResult{}, errors.New("done must be 0 to total")
	}
	if !(in.MinutesLeft >= 0 && in.MinutesLeft <= maxProgressMinutes) {
		return reportProgressResult{}, fmt.Errorf("minutes_left must be 0 to %d", maxProgressMinutes)
	}
	var early error
	if in.CanClose && in.Done < in.Total {
		in.CanClose, early = false, errors.New("the progress is kept, but not can_close: it is for a finished job, with done equal to total")
	}
	s.ReportJobProgress(uint32(in.Done), uint32(in.Total), time.Duration(in.MinutesLeft*float64(time.Minute)), time.Now(),
		func(conversation string) { err = d.noteAgentWork(s.ID(), conversation, in) })
	if err != nil {
		err = fmt.Errorf("the progress is kept, but not pull_requests and can_close: %w", err)
	}
	if err = cmp.Or(err, early); err != nil {
		return reportProgressResult{}, err
	}
	return reportProgressResult{Done: in.Done, Total: in.Total}, nil
}
