package daemon

import (
	"errors"
	"fmt"
	"time"
)

// toolReportProgress is the agents' tool that tells how far a job is.
const toolReportProgress = "report_progress"

// maxProgressSteps is the most steps a job is told in.
const maxProgressSteps = 1000

type reportProgressArgs struct {
	Done  int `json:"done" jsonschema:"Steps finished so far, 0 when starting. Never more than total."`
	Total int `json:"total" jsonschema:"Steps in the whole job, 1 to 1000."`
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
	s.ReportJobProgress(uint32(in.Done), uint32(in.Total), time.Now())
	return reportProgressResult(in), nil
}
