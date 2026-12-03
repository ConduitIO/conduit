// Copyright © 2023 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package standalone

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit-processor-sdk/pprocutils"
	processorv1 "github.com/conduitio/conduit-processor-sdk/proto/processor/v1"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/stealthrocket/wazergo"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/sys"
	"google.golang.org/grpc/codes"
)

const (
	// magicCookieKey and value are used as a very basic verification
	// that a plugin is intended to be launched. This is not a security
	// measure, just a UX feature. If the magic cookie doesn't match,
	// we show human-friendly output.
	magicCookieKey   = "CONDUIT_MAGIC_COOKIE"
	magicCookieValue = "3stnegqd0x02axggy0vrc4izjeq2zik6g7somyb3ye4vy5iivvjm5s1edppl5oja"

	conduitProcessorIDKey = "CONDUIT_PROCESSOR_ID"
	conduitLogLevelKey    = "CONDUIT_LOG_LEVEL"
)

const (
	// ConfigKeyProcessTimeout is the host-reserved processor setting that sets the
	// time limit of one Process call, as a Go duration (for example "30s"). Like
	// the sdk.egress.* keys it is read host-side and never reaches the guest.
	ConfigKeyProcessTimeout = "sdk.process.timeout"

	// DefaultProcessTimeout is the Process time limit when ConfigKeyProcessTimeout
	// is not set. It is deliberately long: its job is to turn a guest that will
	// never answer into a coded error and a degraded pipeline, not to police a
	// slow one. A guest that calls out over the network (embeddings, lookups) can
	// legitimately spend minutes on a large batch, and an operator whose guest is
	// slower than this raises the setting.
	DefaultProcessTimeout = 5 * time.Minute
)

// CodeInvalidProcessTimeout is returned when sdk.process.timeout is not a
// positive Go duration.
var CodeInvalidProcessTimeout = conduiterr.Register("processor.invalid_process_timeout", codes.InvalidArgument)

// Bounds on the lifecycle commands that have no natural caller deadline. They
// are variables only so tests can shrink them; nothing outside tests writes them.
var (
	// specificationTimeout bounds Specification(), whose signature carries no
	// context. It used to be 5s, which a -race build running the interpreter
	// under CI load exceeded (#2981); the point of the bound is to turn a stuck
	// guest into an error, not to police a slow-but-working one.
	specificationTimeout = 30 * time.Second
	// teardownCommandTimeout bounds the Teardown command, so a guest that never
	// answers cannot stall shutdown forever.
	teardownCommandTimeout = 5 * time.Second
	// moduleStopTimeout bounds how long Teardown waits for the module to exit
	// after the command channel is closed, before it kills the module.
	moduleStopTimeout = 5 * time.Second
	// moduleKillWait bounds how long Teardown waits for a module to actually
	// stop after being killed. A guest spinning on the CPU stops within
	// milliseconds; one inside a long host call (a sleep) stops when that call
	// returns, so this is a bound on how long we wait, not a guarantee.
	moduleKillWait = 5 * time.Second
	// moduleKillGrace is how long kill waits for the context cancellation alone
	// to stop the module before falling back to closing it from outside.
	moduleKillGrace = time.Second
)

// ErrCommandTimeout is wrapped by errors from a command that did not complete
// because its context ended (deadline or cancellation; the wrapped ctx.Err()
// says which) or because the plugin had to be killed for not stopping. After a
// command was abandoned mid-flight the processor is unusable (see
// wasmProcessor.abandon), so callers should tear it down.
var ErrCommandTimeout = cerrors.New("processor plugin command did not complete")

type wasmProcessor struct {
	sdk.UnimplementedProcessor
	protoconv protoConverter

	id     string
	logger log.CtxLogger

	// structuredValuesV2 is the guest's declared capability (Specify.Response
	// structured_values_v2). It is read once, from the same Specify response the
	// registry caches at load time, and decides which record shape Process sends
	// and receives: opencdc.v2 for true, opencdc.v1 for false. It is written
	// during specification() (the registry load path, before the processor is
	// handed to a pipeline) and read during Process, so it is never mutated
	// while records flow.
	structuredValuesV2 bool

	// processTimeout bounds one Process call. It is DefaultProcessTimeout unless
	// Configure read ConfigKeyProcessTimeout, and is written only during Configure
	// (before records flow).
	processTimeout time.Duration

	// module is the WASM module that implements the processor
	module api.Module

	// commandRequests is used to send commands to the actual processor (the
	// WASM module)
	commandRequests chan *processorv1.CommandRequest
	// commandResponses is used to communicate replies between the actual
	// processor (the WASM module) and wasmProcessor
	commandResponses chan tuple[*processorv1.CommandResponse, error]

	// abandoned is closed (once, via abandonOnce) when executeCommand gives up on
	// a command whose request the guest already accepted. The guest will still
	// try to deliver that command's response; abandoned lets the host module drop
	// it instead of blocking forever, and makes every later command fail fast so
	// the stale response can never be paired with a newer request (the protocol
	// carries no correlation id).
	abandoned   chan struct{}
	abandonOnce sync.Once

	// cancelRun cancels the context the guest's _start runs under. It is the
	// kill switch: see closeModule.
	cancelRun context.CancelFunc
	// closeOnce guards close(closed) so Teardown can be called more than once.
	closeOnce sync.Once
	// closed is closed when the processor shuts down (closeModule). It is the
	// ONLY shutdown signal: commandRequests is deliberately never closed, because
	// executeCommand may be sending on it concurrently from another goroutine (a
	// Process running while Teardown starts), and a send on a closed channel
	// panics no matter how it is guarded (any "already closed?" check is
	// check-then-act). The host's command_request selects on closed and tells the
	// guest there are no more commands; executeCommand selects on it and refuses.
	closed chan struct{}

	// moduleStopped is used to know when the module stopped running
	moduleStopped chan struct{}
	// moduleError contains the error returned by the module after it stopped
	moduleError error
}

type tuple[T1, T2 any] struct {
	V1 T1
	V2 T2
}

func newWASMProcessor(
	ctx context.Context,

	runtime wazero.Runtime,
	processorModule wazero.CompiledModule,
	hostModule *wazergo.CompiledModule[*hostModuleInstance],
	schemaService pprocutils.SchemaService,
	egressPolicy egress.Policy,

	id string,
	logger log.CtxLogger,
) (*wasmProcessor, error) {
	logger = logger.WithComponent("standalone.wasmProcessor")
	logger.Logger = logger.With().Str(log.ProcessorIDField, id).Logger()
	wasmLogger := newWasmLogWriter(logger, processorModule)

	commandRequests := make(chan *processorv1.CommandRequest)
	commandResponses := make(chan tuple[*processorv1.CommandResponse, error])
	moduleStopped := make(chan struct{})
	abandoned := make(chan struct{})
	closed := make(chan struct{})

	// Build the per-processor egress capability from the resolved policy. The
	// policy is bound here, per instance — never on the shared Registry — so one
	// processor's allowlist cannot leak into another's (a tested isolation
	// invariant). A deny-all policy still yields a Service that refuses every
	// call with ErrHTTPEgressDisabled.
	//
	// The secret resolver is host-side and namespaced (CONDUIT_SECRET_*): it is
	// safe to wire unconditionally because it is only consulted for an
	// AuthSecretRef the per-processor policy already granted, and only on an
	// enabled policy (a deny-all Do never reaches the credential path). The
	// resolver is stateless process-env, so a single value serves every
	// processor; per-processor scope is enforced by the policy's granted refs.
	httpService := egress.New(egressPolicy, logger, egress.WithSecretResolver(egress.EnvSecretResolver{}))

	// instantiate conduit host module and inject it into the context
	logger.Debug(ctx).Msg("instantiating conduit host module")
	ins, err := hostModule.Instantiate(
		ctx,
		hostModuleOptions(
			logger,
			commandRequests,
			commandResponses,
			abandoned,
			closed,
			schemaService,
			httpService,
		),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate conduit host module: %w", err)
	}
	ctx = wazergo.WithModuleInstance(ctx, ins)

	// The guest runs under its OWN cancellable context, detached from the
	// caller's: cancelling the context that created the processor (a pipeline
	// stopping) must not abort the guest mid-command, because a graceful
	// shutdown still has to deliver Teardown. Only closeModule and a Process
	// timeout cancel it, to stop a guest that will not exit. The runtime is built
	// with WithCloseOnContextDone, so cancelling it closes the module even if the
	// guest is spinning on the CPU, see kill and wasmengine.New.
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(ctx))

	logger.Debug(ctx).Msg("instantiating processor module")
	mod, err := runtime.InstantiateModule(
		ctx,
		processorModule,
		wazero.NewModuleConfig().
			WithName(id). // ensure unique module name
			WithEnv(magicCookieKey, magicCookieValue).
			WithEnv(conduitProcessorIDKey, id).
			WithEnv(conduitLogLevelKey, logger.GetLevel().String()).

			// set up logging
			WithStdout(wasmLogger).
			WithStderr(wasmLogger).

			// enable time.Now to include correct wall time
			WithSysWalltime().
			// enable time.Now to include correct monotonic time
			WithSysNanotime().
			// enable time.Sleep to sleep for the correct amount of time, but wake
			// up when the guest is killed: a guest sleeping in a host call is not
			// running guest code, so close-on-context-done cannot reach it until
			// the call returns (#3001).
			WithNanosleep(func(ns int64) {
				t := time.NewTimer(time.Duration(ns))
				defer t.Stop()
				select {
				case <-t.C:
				case <-runCtx.Done():
				}
			}).

			// don't start right away
			WithStartFunctions(),
	)
	if err != nil {
		cancelRun()
		return nil, fmt.Errorf("failed to instantiate processor module: %w", err)
	}

	p := &wasmProcessor{
		id:               id,
		logger:           logger,
		module:           mod,
		commandRequests:  commandRequests,
		commandResponses: commandResponses,
		abandoned:        abandoned,
		closed:           closed,
		moduleStopped:    moduleStopped,
		processTimeout:   DefaultProcessTimeout,
		cancelRun:        cancelRun,
	}

	// Needs to run in a goroutine because the WASM module is blocking as long
	// as the "main" function is running
	go p.run(runCtx)

	return p, nil
}

// run is the main loop of the WASM module. It runs in a goroutine and blocks
// until the module is closed.
func (p *wasmProcessor) run(ctx context.Context) {
	defer close(p.moduleStopped)
	defer p.cancelRun() // release the context's resources once the guest is gone

	_, err := p.module.ExportedFunction("_start").Call(ctx)

	// main function returned, close the module right away
	_ = p.module.Close(ctx)

	if err != nil {
		var exitErr *sys.ExitError
		if cerrors.As(err, &exitErr) {
			if exitErr.ExitCode() == 0 { // All good
				err = nil
			}
		}
	}

	p.moduleError = err
	p.logger.Err(ctx, err).Msg("WASM module stopped")
}

func (p *wasmProcessor) Specification() (sdk.Specification, error) {
	return p.specification(context.Background())
}

// specification is Specification with a caller context: the command is bounded
// by whichever expires first, ctx or specificationTimeout.
func (p *wasmProcessor) specification(ctx context.Context) (sdk.Specification, error) {
	req := &processorv1.CommandRequest{
		Request: &processorv1.CommandRequest_Specify{
			Specify: &processorv1.Specify_Request{},
		},
	}

	ctx, cancel := context.WithTimeout(ctx, specificationTimeout)
	defer cancel()

	resp, err := p.executeCommand(ctx, req)
	if err != nil {
		return sdk.Specification{}, err
	}

	switch specResp := resp.Response.(type) {
	case *processorv1.CommandResponse_Specify:
		// Record the guest's capability before returning the spec. The flag is
		// additive and defaults to false, so an old guest — whose SDK predates
		// structured_values_v2 — yields false here and keeps getting v1 records.
		p.structuredValuesV2 = specResp.Specify.GetStructuredValuesV2()
		spec, err := p.protoconv.specification(specResp.Specify)
		if err != nil {
			return sdk.Specification{}, err
		}
		return spec, nil
	default:
		return sdk.Specification{}, fmt.Errorf("unexpected response type: %T", resp)
	}
}

func (p *wasmProcessor) Configure(ctx context.Context, config config.Config) error {
	// ConfigKeyProcessTimeout is the host's, not the guest's: read it here and do
	// not forward it, so a guest that validates its parameters strictly does not
	// reject it as unknown (same contract as the sdk.egress.* keys).
	if raw, ok := config[ConfigKeyProcessTimeout]; ok {
		d, err := parseProcessTimeout(raw)
		if err != nil {
			return err
		}
		p.processTimeout = d
		guestConfig := make(map[string]string, len(config)-1)
		for k, v := range config {
			if k != ConfigKeyProcessTimeout {
				guestConfig[k] = v
			}
		}
		config = guestConfig
	}

	req := &processorv1.CommandRequest{
		Request: &processorv1.CommandRequest_Configure{
			Configure: &processorv1.Configure_Request{
				Parameters: config,
			},
		},
	}

	resp, err := p.executeCommand(ctx, req)
	if err != nil {
		return err
	}

	switch resp.Response.(type) {
	case *processorv1.CommandResponse_Configure:
		return nil
	default:
		return fmt.Errorf("unexpected response type: %T", resp)
	}
}

func (p *wasmProcessor) Open(ctx context.Context) error {
	req := &processorv1.CommandRequest{
		Request: &processorv1.CommandRequest_Open{
			Open: &processorv1.Open_Request{},
		},
	}

	resp, err := p.executeCommand(ctx, req)
	if err != nil {
		return err
	}

	switch resp.Response.(type) {
	case *processorv1.CommandResponse_Open:
		return nil
	default:
		return fmt.Errorf("unexpected response type: %T", resp)
	}
}

func (p *wasmProcessor) Process(ctx context.Context, records []opencdc.Record) []sdk.ProcessedRecord {
	// Pick the wire shape from the guest's declared capability and use the same
	// shape end to end. A capable guest gets opencdc.v2 (lossless); an old guest
	// keeps opencdc.v1, where a wide integer is refused here, before the command
	// is sent — it is never rounded and never sent as a v2 record.
	procReq := &processorv1.Process_Request{}
	var err error
	if p.structuredValuesV2 {
		procReq.RecordsV2, err = p.protoconv.recordsV2(records)
	} else {
		procReq.Records, err = p.protoconv.records(records)
	}
	if err != nil {
		p.logger.Err(ctx, err).Msg("failed to convert records to proto")
		return []sdk.ProcessedRecord{sdk.ErrorRecord{Error: err}}
	}

	req := &processorv1.CommandRequest{
		Request: &processorv1.CommandRequest_Process{
			Process: procReq,
		},
	}

	// Invariant 3: a guest that never answers must not stall the node for as long
	// as the caller's context lives. The call gets its own deadline, and what
	// happens when it passes is decided in processTimedOut.
	pctx := ctx
	// guard: wasm-process-timeout-bounds-call tests=^TestWASMProcessor_Process_Timeout_Spin$
	if p.processTimeout > 0 {
		var cancel context.CancelFunc
		pctx, cancel = context.WithTimeout(ctx, p.processTimeout)
		defer cancel()
	}

	resp, err := p.executeCommand(pctx, req)
	if err != nil {
		// Only our own deadline is a timeout. The caller's context ending (the
		// pipeline stopping) is not the guest's fault and keeps its plain error.
		// guard: wasm-process-timeout-is-coded tests=^TestWASMProcessor_Process_Timeout_Spin$
		if ctx.Err() == nil && cerrors.Is(pctx.Err(), context.DeadlineExceeded) {
			return p.processTimedOut(ctx, len(records), err)
		}
		return []sdk.ProcessedRecord{sdk.ErrorRecord{Error: err}}
	}

	switch procResp := resp.Response.(type) {
	case *processorv1.CommandResponse_Process:
		processedRecords, err := p.protoconv.processedRecords(procResp.Process.Records)
		if err != nil {
			p.logger.Err(ctx, err).Msg("failed to convert processed records from proto")
			return []sdk.ProcessedRecord{sdk.ErrorRecord{Error: err}}
		}
		return processedRecords
	default:
		err := fmt.Errorf("unexpected response type: %T", resp)
		return []sdk.ProcessedRecord{sdk.ErrorRecord{Error: err}}
	}
}

// processTimedOut handles a Process call that did not finish within
// processTimeout. cause is the error executeCommand returned.
//
// The guest is in an unknown state: it may be half way through a batch, and its
// late answer must never be paired with a later request. So the processor is
// abandoned (every later command fails fast) and the guest is terminated: the
// runtime is built with close-on-context-done, so cancelling the guest's context
// stops it even in a CPU loop and releases its goroutine and core (#3001).
//
// Invariant 1/3: every record of the call is nacked with [panicguard.
// CodeProcessorTimeout], one error record each, so the DLQ policy decides and
// nothing is acked or dropped. The node boundary treats that code like a
// recovered panic and degrades the pipeline instead of calling this processor
// again (panicguard.Unusable).
func (p *wasmProcessor) processTimedOut(ctx context.Context, n int, cause error) []sdk.ProcessedRecord {
	p.abandon()
	guestStopped := true
	fate := "the guest was terminated"
	// guard: wasm-process-timeout-kills-guest tests=^TestWASMProcessor_Process_Timeout_Spin$
	if !p.kill(moduleKillWait) {
		guestStopped = false
		fate = "the guest could not be confirmed stopped (it is blocked in a host call)"
	}

	p.logger.Error(ctx).
		Str("code", panicguard.CodeProcessorTimeout.Reason()).
		Dur("timeout", p.processTimeout).
		Int("records", n).
		Bool("guest_stopped", guestStopped).
		Msg("processor did not finish Process in time, guest terminated")

	ce := conduiterr.Wrap(panicguard.CodeProcessorTimeout, fmt.Sprintf(
		"standalone processor %q did not finish Process within %v (%d record(s)); %s",
		p.id, p.processTimeout, n, fate), cause)
	ce.ConfigPath = "/settings/" + ConfigKeyProcessTimeout
	ce.Suggestion = "the guest hung or is slower than the limit. If it is only slow, raise " +
		ConfigKeyProcessTimeout + " in the processor settings; otherwise fix the hang. The records were " +
		"nacked, and the pipeline stops because the processor is not called again after a timeout. " +
		"See docs/operations/processor-timeout.md"

	out := make([]sdk.ProcessedRecord, n)
	for i := range out {
		out[i] = sdk.ErrorRecord{Error: ce}
	}
	return out
}

// parseProcessTimeout parses ConfigKeyProcessTimeout. There is no way to turn
// the limit off: a processor that may hang forever is the bug this setting
// closes, so a zero or negative value is refused rather than read as "no limit".
func parseProcessTimeout(raw string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d <= 0 {
		ce := conduiterr.New(CodeInvalidProcessTimeout, fmt.Sprintf(
			"invalid %s: %q is not a positive duration", ConfigKeyProcessTimeout, raw))
		ce.ConfigPath = "/settings/" + ConfigKeyProcessTimeout
		ce.Suggestion = `use a Go duration greater than zero, for example "30s" or "10m"`
		return 0, ce
	}
	return d, nil
}

func (p *wasmProcessor) Teardown(ctx context.Context) error {
	var teardownErr error
	if p.isAbandoned() {
		// The guest is still busy with (or stuck on) a command we stopped waiting
		// for, so it cannot service a Teardown command; closeModule below still
		// asks it to exit and, if it does not, tries to kill it (best effort on the
		// live runtime, see kill). Skipping the guest's own Teardown handler here is
		// accepted: standalone processors are stateless by contract, so there is
		// nothing the handler must flush (DeVaris, review of #2996).
		teardownErr = cerrors.Errorf("skipping teardown command: %w", ErrCommandTimeout)
	} else {
		tctx, cancel := context.WithTimeout(ctx, teardownCommandTimeout)
		teardownErr = p.executeTeardownCommand(tctx)
		cancel()
	}
	// close module regardless of teardown error
	stopErr := p.closeModule(ctx)

	// moduleError is written by run before it closes moduleStopped; only read it
	// once that has happened (closeModule may have given up and killed the module).
	var moduleErr error
	select {
	case <-p.moduleStopped:
		moduleErr = p.moduleError
	default:
	}

	return cerrors.Join(teardownErr, stopErr, moduleErr)
}

func (p *wasmProcessor) executeTeardownCommand(ctx context.Context) error {
	req := &processorv1.CommandRequest{
		Request: &processorv1.CommandRequest_Teardown{
			Teardown: &processorv1.Teardown_Request{},
		},
	}

	resp, err := p.executeCommand(ctx, req)
	if err != nil {
		return err
	}
	switch resp.Response.(type) {
	case *processorv1.CommandResponse_Teardown:
		return nil
	default:
		return fmt.Errorf("unexpected response type: %T", resp)
	}
}

func (p *wasmProcessor) closeModule(ctx context.Context) error {
	// Closing p.closed makes the host's command_request return an error code to
	// the WASM module, signaling it to exit. Once: Teardown may be called again.
	p.closeOnce.Do(func() { close(p.closed) })

	timer := time.NewTimer(moduleStopTimeout)
	defer timer.Stop()

	select {
	case <-timer.C:
		if p.stopped() {
			return nil // it exited just as the timer fired: not a kill
		}
		// The guest neither answered nor exited (stuck inside a command, or
		// spinning). Kill it rather than wait forever.
		p.logger.Error(ctx).Msg("processor plugin did not stop in time, killing plugin")
		if !p.kill(moduleKillWait) {
			return fmt.Errorf("processor plugin did not stop within %v and could not be confirmed dead after %v: %w", moduleStopTimeout, moduleKillWait, ErrCommandTimeout)
		}
		return fmt.Errorf("processor plugin did not stop within %v and was killed: %w", moduleStopTimeout, ErrCommandTimeout)
	case <-ctx.Done():
		if p.stopped() {
			return nil // select can pick ctx.Done even though the guest already exited cleanly
		}
		// The caller will not wait: kill without waiting for confirmation.
		p.logger.Error(ctx).Msg("context canceled while waiting for teardown, killing plugin")
		p.cancelRun()
		return ctx.Err()
	case <-p.moduleStopped:
		return nil
	}
}

// kill stops the guest and reports whether the module stopped within wait.
//
// It first cancels the context the guest's _start runs under. Every runtime
// Conduit builds has close-on-done (see wasmengine.New), so wazero then closes
// the module from inside the guest's own call, which stops even a guest spinning
// in pure computation and does not race with its host calls. A guest sleeping
// in time.Sleep is woken by the same cancel (see the nanosleep in
// newWASMProcessor). After moduleKillGrace we fall back to
// Module.CloseWithExitCode from this goroutine, which only matters for a runtime
// built without close-on-done (a test seam): it is best effort, does not stop a
// CPU-bound guest and can race with a guest host call in flight.
//
// A guest blocked in a host call that ignores the context (a sleep) is only
// seen to stop when that call returns, so false means "not confirmed dead",
// not "still running forever".
func (p *wasmProcessor) kill(wait time.Duration) bool {
	p.cancelRun()
	if p.waitStopped(moduleKillGrace) {
		return true
	}
	_ = p.module.CloseWithExitCode(context.Background(), 1)
	return p.waitStopped(wait)
}

func (p *wasmProcessor) waitStopped(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.moduleStopped:
		return true
	case <-t.C:
		return false
	}
}

// executeCommand sends a command request to the WASM module and waits for the
// response. It returns the response, or an error if the response is an error.
// If the context is done, it returns an error wrapping both ctx.Err() and
// ErrCommandTimeout.
//
// If ctx ends AFTER the guest accepted the request, the command is abandoned:
// the guest keeps running it and will try to deliver a response nobody reads.
// The processor is marked unusable (see abandon) and later commands fail fast
// rather than risk pairing that stale response with a newer request.
func (p *wasmProcessor) executeCommand(ctx context.Context, req *processorv1.CommandRequest) (*processorv1.CommandResponse, error) {
	select {
	case <-p.closed:
		return nil, p.shutDownError(req)
	case <-p.abandoned:
		return nil, p.abandonedError(req)
	default:
	}

	select {
	case <-ctx.Done():
		// Nothing was sent, so nothing is outstanding: not an abandonment.
		return nil, fmt.Errorf("%w while sending command %T: %w", ErrCommandTimeout, req.Request, ctx.Err())
	case <-p.closed:
		// Shutdown began after the check above. commandRequests is never closed,
		// so reaching the send case below would be harmless, but there is no
		// longer a guest to take the request.
		return nil, p.shutDownError(req)
	case <-p.moduleStopped:
		return nil, cerrors.Errorf("processor plugin stopped while trying to send command %T: %w", req.Request, plugin.ErrPluginNotRunning)
	case p.commandRequests <- req:
	}

	// wait for the response from the WASM module
	var resp *processorv1.CommandResponse
	var err error
	select {
	case <-ctx.Done():
		// The guest is still working on req and will want to send a response. Kill
		// is left to Teardown; here we only make sure nothing blocks on it.
		p.abandon()
		return nil, fmt.Errorf("%w while waiting for response to command %T: %w", ErrCommandTimeout, req.Request, ctx.Err())
	case <-p.moduleStopped:
		return nil, cerrors.Errorf("processor plugin stopped while waiting for response to command %T: %w", req.Request, plugin.ErrPluginNotRunning)
	case crTuple := <-p.commandResponses:
		resp, err = crTuple.V1, crTuple.V2
	}

	if err != nil {
		return nil, err
	}

	// check if the response is an error
	if errResp, ok := resp.Response.(*processorv1.CommandResponse_Error); ok {
		return nil, p.protoconv.error(errResp.Error)
	}

	return resp, nil
}

// abandon records that a command was given up on. It is idempotent.
func (p *wasmProcessor) abandon() {
	p.abandonOnce.Do(func() { close(p.abandoned) })
}

func (p *wasmProcessor) isAbandoned() bool {
	select {
	case <-p.abandoned:
		return true
	default:
		return false
	}
}

func (p *wasmProcessor) abandonedError(req *processorv1.CommandRequest) error {
	return cerrors.Errorf("refusing command %T: an earlier command was abandoned and the plugin must be torn down: %w", req.Request, ErrCommandTimeout)
}

func (p *wasmProcessor) shutDownError(req *processorv1.CommandRequest) error {
	return cerrors.Errorf("processor plugin is shut down, cannot send command %T: %w", req.Request, plugin.ErrPluginNotRunning)
}

// stopped reports whether the module has already stopped, without blocking.
func (p *wasmProcessor) stopped() bool {
	select {
	case <-p.moduleStopped:
		return true
	default:
		return false
	}
}
