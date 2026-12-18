package platform

import (
	"errors"
	"strconv"
	"strings"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/sizing"
)

func sizingOperation(kind string) bool {
	return kind == contract.PinSize || kind == contract.UndoSize || kind == contract.AutoSize
}
func (s *Server) sizingTarget(j jobs, req contract.OperationPreview) (contract.Job, workloadSizing, error) {
	id, err := strconv.ParseInt(req.Target, 10, 64)
	if err != nil || id <= 0 {
		return contract.Job{}, workloadSizing{}, errInvalid
	}
	job, err := j.Get(id)
	if err != nil {
		return job, workloadSizing{}, err
	}
	if job.InstallationID != s.cfg.InstallationID || !strings.EqualFold(job.Repository, s.cfg.Repository) {
		return job, workloadSizing{}, errDenied
	}
	state, err := s.loadSizing(j, job)
	if errors.Is(err, errWorkloadIdentity) {
		return job, state, errConflict
	}
	return job, state, err
}
func (s *Server) sizingChange(state *workloadSizing, req contract.OperationPreview) (sizing.Decision, error) {
	p := s.cfg.sizingPolicy()
	switch req.Kind {
	case contract.PinSize:
		return sizing.Pin(p, &state.Policy, req.Size)
	case contract.UndoSize:
		return sizing.Undo(p, &state.Policy)
	case contract.AutoSize:
		return sizing.Auto(p, &state.Policy)
	default:
		return sizing.Decision{}, errInvalid
	}
}
func (s *Server) previewSizing(j jobs, req contract.OperationPreview) (*contract.SizingDecision, int64, error) {
	_, state, err := s.sizingTarget(j, req)
	if err != nil {
		return nil, 0, err
	}
	decision, err := s.sizingChange(&state, req)
	if err != nil {
		return nil, 0, errConflict
	}
	return &decision, state.Revision, nil
}
func (s *Server) commitSizing(j jobs, req contract.OperationPreview) (*contract.SizingDecision, error) {
	_, state, err := s.sizingTarget(j, req)
	if err != nil {
		return nil, err
	}
	decision, err := s.sizingChange(&state, req)
	if err != nil {
		return nil, errConflict
	}
	state.Revision++
	if err := j.PutMeta(sizingKind, state.Policy.WorkloadKey, state); err != nil {
		return nil, err
	}
	return &decision, nil
}
