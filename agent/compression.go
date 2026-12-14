package agent

import (
	"context"
	"errors"
	"slices"

	vcontext "velocitylabs.cc/sdk/context"
	"velocitylabs.cc/sdk/provider"
)

type compressionJob struct {
	cut    int
	cancel context.CancelFunc
	done   <-chan CompressionStatus
}

func (j *compressionJob) running() bool { return j.done != nil }
func (j *compressionJob) cancelPending() {
	if j.cancel != nil {
		j.cancel()
	}
	*j = compressionJob{}
}

// Stop speculating before the next request can exhaust the context window.
func compressionUrgent(cfg AutoCompress, history []Event, reported int) bool {
	if cfg.ContextWindow <= 0 {
		return false
	}
	if reported <= 0 {
		reported = vcontext.EstimateTokens(vcontext.ActiveHistory(history))
	} else {
		for i := len(history) - 1; i >= 0 && history[i].Kind != EventKindAssistant; i-- {
			reported += vcontext.EstimateTokens(history[i : i+1])
		}
	}
	return reported >= cfg.ContextWindow*95/100
}

func (j *compressionJob) start(ctx context.Context, r Runner, cfg AutoCompress, sessionID string, tools []provider.ToolDef, history []Event, reported int) {
	ok, reason := vcontext.ShouldAutoCompressWithTokens(cfg, history, reported)
	if !ok {
		return
	}
	head, _, ok := vcontext.SplitUnansweredTail(history)
	if !ok || len(head) <= vcontext.LastBoundaryIndex(history) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan CompressionStatus, 1)
	*j = compressionJob{cut: len(head), cancel: cancel, done: done}
	r.emitCompression(CompressionStatus{Reason: reason})
	if r.BackgroundCompression {
		head = CloneEvents(head)
		tools = provider.CloneRequestConfiguration(&provider.RequestConfiguration{Tools: tools}).Tools
	}
	compress := func() {
		var result CompressionResult
		var err error
		if r.Compress != nil {
			result, err = r.Compress(ctx, head, tools, r.Root)
		} else {
			result, err = vcontext.CompressConversation(ctx, r.Provider, r.Model, r.ModelExtra, head, CompressionRequestOptions{
				PromptCacheKey: vcontext.PromptCacheKeyForSession(r.Provider, r.PromptCacheEnabled, sessionID),
				Tools:          tools, Root: r.Root, FileReader: r.FileReader,
			})
		}
		if err == nil && len(result.History) == 0 {
			err = errors.New("compression returned empty history")
		}
		done <- CompressionStatus{
			Done: true, Reason: reason, Err: err,
			Summary: result.Summary, RetainedFiles: result.RetainedFiles, History: result.History,
			OriginalTokens: result.OriginalTokens, CompressedTokens: result.CompressedTokens,
		}
	}
	if r.BackgroundCompression {
		go compress()
	} else {
		compress()
	}
}

// Only the foreground loop touches live history. The cut is after a complete
// assistant/tool batch, before any unanswered prompts or later configuration.
func (j *compressionJob) take(ctx context.Context, history []Event, wait bool) (CompressionStatus, bool) {
	var status CompressionStatus
	if wait {
		select {
		case <-ctx.Done():
			return status, false
		case status = <-j.done:
		}
	} else {
		select {
		case status = <-j.done:
		default:
			return status, false
		}
	}
	defer j.cancelPending()
	if ctx.Err() != nil {
		return status, false
	}
	if status.Err != nil {
		return status, true
	}
	tail := history[j.cut:]
	if len(tail) > 0 {
		extra := vcontext.EstimateTokens(tail)
		status.OriginalTokens += extra
		tail = CloneEvents(tail)
		for i := len(tail) - 1; i >= 0; i-- {
			if tail[i].Kind == EventKindTool {
				notice := InternalEvent("<internal_context>\nThe session was compacted in the background while these tools ran. Some file contents may no longer be in context. Re-read any missing files as needed.\n</internal_context>")
				tail = slices.Insert(tail, i+1, notice)
				extra += vcontext.EstimateTokens([]Event{notice})
				break
			}
		}
		status.CompressedTokens += extra
		if i := vcontext.LastBoundaryIndex(status.History); i >= 0 && status.History[i].CompressionData != nil {
			status.History[i].CompressionData.ReplayedEvents = len(tail)
		}
		status.History = append(status.History, tail...)
	}
	return status, true
}
