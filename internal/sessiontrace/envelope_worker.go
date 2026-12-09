package sessiontrace

import (
	"strings"
	"unicode"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

// envMaxWorkerSpans caps the worker spans of one session.
const envMaxWorkerSpans = 256

// envWorkerIdx is one distinct spawn: the record index of its first
// worker.started and of its first close after it (-1: none).
type envWorkerIdx struct {
	spawn        string
	start, close int
}

// envWorkerSpans returns one span per distinct spawn, in worker.started order,
// and whether the envMaxWorkerSpans cap dropped one.
func envWorkerSpans(sv sessionView) ([]envWorker, bool) {
	var out []envWorker
	usages := envUsageBySpawn(sv)
	for _, w := range envIndexWorkers(sv) {
		if w.close < 0 && !sv.Final {
			continue
		}
		if len(out) == envMaxWorkerSpans {
			return out, true
		}
		out = append(out, envWorkerSpan(sv, w.start, w.close, usages[w.spawn]))
	}
	return out, false
}

// envIndexWorkers indexes the distinct spawns in worker.started order. A close
// counts only after the spawn's first worker.started, and the first such close
// wins; the closes are indexed in one pass.
func envIndexWorkers(sv sessionView) []envWorkerIdx {
	idx := map[string]int{}
	var order []envWorkerIdx
	for i, r := range sv.Records {
		switch r.Event {
		case events.WorkerStarted:
			spawn := dataString(r.Data, "spawn")
			if _, ok := idx[spawn]; !ok {
				idx[spawn] = len(order)
				order = append(order, envWorkerIdx{spawn, i, -1})
			}
		case events.WorkerFinished, events.WorkerFailed:
			if k, ok := idx[dataString(r.Data, "spawn")]; ok && order[k].close < 0 {
				order[k].close = i
			}
		}
	}
	return order
}

// envUsageBySpawn indexes the last parseable worker.usage of each spawn in one
// pass over the records; a spawn without usage has no entry.
func envUsageBySpawn(sv sessionView) map[string]telemetry.WorkerUsage {
	out := map[string]telemetry.WorkerUsage{}
	for _, r := range sv.Records {
		if r.Event != telemetry.WorkerUsageEvent {
			continue
		}
		if u, ok := telemetry.ParseWorkerUsage(r.Data); ok {
			out[u.Spawn] = u
		}
	}
	return out
}

// envWorkerExit is the exit code of the worker.finished at closeIdx; ok is
// false when closeIdx is not a worker.finished carrying one.
func envWorkerExit(sv sessionView, closeIdx int) (code int64, ok bool) {
	if closeIdx < 0 || sv.Records[closeIdx].Event != events.WorkerFinished {
		return 0, false
	}
	return dataInt(sv.Records[closeIdx].Data, "exit_code")
}

// envWorkerSpan builds the worker span started by Records[si] and closed by
// Records[closeIdx] (-1: the session end), carrying usage, the spawn's last
// parseable worker.usage (zero when none).
func envWorkerSpan(sv sessionView, si, closeIdx int, usage telemetry.WorkerUsage) envWorker {
	started := sv.Records[si]
	spawn := dataString(started.Data, "spawn")
	agent := envPrintable(usage.Persona)
	if agent == "" {
		agent = "worker"
	}
	attrs := envNewAttrs(sv, 24)
	attrs = append(attrs,
		telemetry.AttrGenAIOperationName.String("invoke_agent"),
		telemetry.AttrGenAIAgentName.String(agent),
		telemetry.AttrAgentDepth.Int64(0))
	if pid, ok := dataInt(started.Data, "pid"); ok {
		attrs = append(attrs, telemetry.AttrWorkerPID.Int64(pid))
	}
	if kv, ok := telemetry.TokenAttr(telemetry.AttrWorkerSpawn, spawn); ok {
		attrs = append(attrs, kv)
	}
	exitCode, exitOK := envWorkerExit(sv, closeIdx)
	if exitOK {
		attrs = append(attrs, telemetry.AttrRunExitCode.Int64(exitCode))
	}
	attrs = envUsageAttrs(attrs, usage)
	sp := Span{
		Name:           "worker",
		Identity:       telemetry.IdentityWorker(spawn),
		ParentIdentity: telemetry.IdentityRun,
		Start:          sv.Times[si],
		Attrs:          attrs,
	}
	seq, open := envFinish(sv, &sp, closeIdx)
	switch {
	case closeIdx >= 0 && sv.Records[closeIdx].Event == events.WorkerFailed:
		sp.Status, sp.StatusDescription = codes.Error, statusWorkerFailed
	case exitOK && exitCode != 0:
		sp.Status, sp.StatusDescription = codes.Error, statusWorkerExit
	}
	return envWorker{
		envSpan: envSpan{Span: sp, CloseSeq: seq, OpenAtEnd: open},
		Spawn:   spawn, StartSeq: started.Seq,
	}
}

// envPrintable drops control (Cc), format (Cf), line-separator (Zl) and
// paragraph-separator (Zp) characters from s.
func envPrintable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, s)
}

// envUsageAttrs appends the present model, harness and token attributes of
// usage to attrs.
func envUsageAttrs(attrs []attribute.KeyValue, usage telemetry.WorkerUsage) []attribute.KeyValue {
	for _, s := range []struct {
		key attribute.Key
		val string
	}{
		{telemetry.AttrGenAIRequestModel, usage.RequestModel},
		{telemetry.AttrGenAIResponseModel, usage.ResponseModel},
		{telemetry.AttrGenAIProviderName, usage.Provider},
		{telemetry.AttrRequestEffort, usage.Effort},
		{telemetry.AttrHarnessName, usage.HarnessName},
		{telemetry.AttrHarnessVersion, usage.HarnessVersion},
	} {
		if v := envPrintable(s.val); v != "" {
			attrs = append(attrs, s.key.String(v))
		}
	}
	for _, c := range []struct {
		key attribute.Key
		val *int64
	}{
		{telemetry.AttrGenAIUsageInputTokens, usage.InputTokens},
		{telemetry.AttrGenAIUsageOutputTokens, usage.OutputTokens},
		{telemetry.AttrGenAIUsageCacheReadInputTokens, usage.CacheReadTokens},
		{telemetry.AttrGenAIUsageCacheCreationInputTokens, usage.CacheWriteTokens},
		{telemetry.AttrUsageTotalInputTokens, usage.TotalInputTokens},
		{telemetry.AttrUsageTotalOutputTokens, usage.TotalOutputTokens},
		{telemetry.AttrAgentToolCalls, usage.ToolCalls},
		{telemetry.AttrAgentSubagentCalls, usage.SubagentCalls},
	} {
		if c.val != nil {
			attrs = append(attrs, c.key.Int64(*c.val))
		}
	}
	return attrs
}
