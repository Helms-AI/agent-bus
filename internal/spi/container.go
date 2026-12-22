package spi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// ResolutionTier records how a provider or fallback was selected.
type ResolutionTier string

const (
	TierEnv          ResolutionTier = "env"
	TierWorkspace    ResolutionTier = "workspace"
	TierUserBinding  ResolutionTier = "user-binding"
	TierAutoPriority ResolutionTier = "auto-priority"
	TierFallback     ResolutionTier = "fallback"
)

// CandidateTrace records diagnostic eligibility details for one discovered provider.
type CandidateTrace struct {
	ID              string `json:"id"`
	Status          string `json:"status"` // eligible | skipped
	Reason          string `json:"reason,omitempty"`
	ContractVersion string `json:"contractVersion,omitempty"`
	Transport       string `json:"transport,omitempty"`
	Priority        int    `json:"priority,omitempty"`
}

// SelectedProvider represents a resolved on-disk provider descriptor ready for invocation.
type SelectedProvider struct {
	Descriptor      ProviderDescriptor
	File            string
	ContractVersion string
}

// ResolutionPlan captures the ordered candidates and tier selected for a contract.
type ResolutionPlan struct {
	Contract      string
	ContractRange string
	Tier          ResolutionTier
	Directive     string
	Selected      []SelectedProvider
	Candidates    []CandidateTrace
	userBinding   ContractBinding
}

// ResolveOptions configures provider candidate discovery.
type ResolveOptions struct {
	ContractRange    string
	RequiredFeatures []string
	WorkspaceRoot    string
}

// InvokeOptions configures singleton or collection SPI invocations.
type InvokeOptions struct {
	ContractRange    string
	RequiredFeatures []string
	WorkspaceRoot    string
	Caller           string
	Harness          string
	Timeout          time.Duration
}

// InvokeResult holds the typed result and provenance of a singleton SPI call.
type InvokeResult[TResult any] struct {
	OK              bool
	Provider        string
	ContractVersion string
	Transport       string
	Tier            ResolutionTier
	Result          TResult
	Error           *WireError
}

// PipelineStageResult records one stage's outcome in a pipeline SPI invocation.
type PipelineStageResult[TResult any] struct {
	Provider string
	OK       bool
	Result   TResult
	Error    *WireError
}

// PipelineOptions configures pipeline SPI invocations (e.g., policy-guard@1).
type PipelineOptions[TResult any] struct {
	InvokeOptions
	FailClosed     bool
	ShouldStopFn   func(TResult) bool
	OnStageErrFn   func(providerID string, err *WireError) TResult
	IgnoreErrorFn  func(*WireError) bool
	DecodeResultFn func(json.RawMessage) (TResult, error)
}

// PipelineResult holds the final verdict and per-stage trace of a pipeline invocation.
type PipelineResult[TResult any] struct {
	OK        bool
	Tier      ResolutionTier
	Final     TResult
	ShortCirc bool
	Stages    []PipelineStageResult[TResult]
}

// TransportInvokeInput bundles parameters passed to a TransportDriver.
type TransportInvokeInput struct {
	Descriptor ProviderDescriptor
	Op         string
	Params     json.RawMessage
	Context    WireRequestContext
	Env        map[string]string
	Timeout    time.Duration
}

// TransportDriver abstracts concrete SPI transports (GoF Strategy).
type TransportDriver interface {
	Kind() string
	RequiresStrictPermissions() bool
	Invoke(ctx context.Context, in TransportInvokeInput) RawWireResponse
}

// ContainerOptions configures a Harness SPI IoC Container.
type ContainerOptions struct {
	Env           map[string]string
	WorkspaceRoot string
	Caller        string
	DefaultTimout time.Duration
}

// Container resolves SPI providers and invokes typed contract operations.
type Container struct {
	env           map[string]string
	workspaceRoot string
	caller        string
	defaultTimout time.Duration
	drivers       map[string]TransportDriver
}

// NewContainer constructs a Harness SPI Container with built-in static, state, exec, and unix IPC drivers.
func NewContainer(opts ContainerOptions) *Container {
	env := opts.Env
	if env == nil {
		env = EnvFromOS()
	}
	timeout := opts.DefaultTimout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	caller := opts.Caller
	if caller == "" {
		caller = "agent-bus"
	}
	c := &Container{
		env:           env,
		workspaceRoot: opts.WorkspaceRoot,
		caller:        caller,
		defaultTimout: timeout,
		drivers:       make(map[string]TransportDriver),
	}
	c.UseTransport(&StaticTransportDriver{})
	c.UseTransport(&StateTransportDriver{})
	c.UseTransport(&ExecTransportDriver{})
	c.UseTransport(&UnixIPCTransportDriver{})
	return c
}

// UseTransport registers or overrides a TransportDriver by kind (GoF Strategy).
func (c *Container) UseTransport(driver TransportDriver) {
	if c == nil || driver == nil {
		return
	}
	c.drivers[driver.Kind()] = driver
}

func randomReqID() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	return "req_" + hex.EncodeToString(buf[:])
}

func workspaceHash(repoRoot string) string {
	abs, err := filepath.Abs(repoRoot)
	if err != nil {
		abs = repoRoot
	}
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:])[:12]
}

func readTypedJSON[T any](filePath string) (T, bool) {
	var zero T
	if filePath == "" {
		return zero, false
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return zero, false
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero, false
	}
	return out, true
}

func readBindings(env map[string]string, workspaceRoot string) (ContractBinding, ContractBinding) {
	var userB, wsB ContractBinding
	if bf, ok := readTypedJSON[BindingsFile](BindingsPath(env)); ok && bf.Contracts != nil {
		userB = bf.Contracts["__noop__"]
	}
	_ = userB
	return userB, wsB
}

func loadContractBindings(contractID string, env map[string]string, workspaceRoot string) (ContractBinding, ContractBinding) {
	var userBind, wsBind ContractBinding
	if bf, ok := readTypedJSON[BindingsFile](BindingsPath(env)); ok && bf.Contracts != nil {
		userBind = bf.Contracts[contractID]
	}
	if workspaceRoot != "" {
		wsPath := filepath.Join(workspaceRoot, ".harness-spi.json")
		if wf, ok := readTypedJSON[WorkspaceBindingsFile](wsPath); ok && wf.Bindings != nil {
			wsBind = wf.Bindings[contractID]
		}
	}
	return userBind, wsBind
}

// ResolveCandidates discovers and ranks eligible providers for contractID honoring
// env overrides, workspace bindings, user bindings.json, SemVer ranges, permissions, and priority.
func (c *Container) ResolveCandidates(contractID string, opts ResolveOptions) ResolutionPlan {
	wsRoot := opts.WorkspaceRoot
	if wsRoot == "" {
		wsRoot = c.workspaceRoot
	}
	plan := ResolutionPlan{
		Contract:      contractID,
		ContractRange: opts.ContractRange,
		Tier:          TierAutoPriority,
		Directive:     "auto",
	}
	if !IsValidContractID(contractID) {
		plan.Tier = TierFallback
		plan.Directive = "invalid-contract"
		return plan
	}
	if !CanReadGlobalSPIRegistry(c.env) {
		plan.Tier = TierFallback
		plan.Directive = "isolated-test-fallback"
		return plan
	}

	envVar := ContractBindEnvVar(contractID)
	envVal := strings.TrimSpace(c.env[envVar])
	userBind, wsBind := loadContractBindings(contractID, c.env, wsRoot)
	plan.userBinding = userBind

	if envVal == "disabled" || envVal == "builtin" {
		plan.Tier = TierEnv
		plan.Directive = envVal
		return plan
	}
	if wsBind.Provider == "disabled" || wsBind.Provider == "builtin" {
		plan.Tier = TierWorkspace
		plan.Directive = wsBind.Provider
		return plan
	}
	if userBind.Provider == "disabled" || userBind.Provider == "builtin" {
		plan.Tier = TierUserBinding
		plan.Directive = userBind.Provider
		return plan
	}

	disabledSet := make(map[string]bool)
	for _, id := range userBind.Disabled {
		disabledSet[id] = true
	}
	for _, id := range wsBind.Disabled {
		disabledSet[id] = true
	}

	var activeRanges []string
	for _, r := range []string{opts.ContractRange, wsBind.ContractRange, userBind.ContractRange} {
		if strings.TrimSpace(r) != "" {
			activeRanges = append(activeRanges, strings.TrimSpace(r))
		}
	}

	dir := ContractProvidersDir(contractID, c.env)
	ents, err := os.ReadDir(dir)
	if err != nil {
		plan.Tier = TierFallback
		plan.Directive = "no-providers"
		return plan
	}

	var eligible []SelectedProvider
	for _, ent := range ents {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		file := filepath.Join(dir, ent.Name())
		desc, ok := readTypedJSON[ProviderDescriptor](file)
		if !ok || desc.ID == "" || desc.Contract != contractID {
			continue
		}
		effVer := strings.TrimSpace(desc.ContractVersion)
		if effVer == "" {
			effVer = DefaultContractVersion(contractID)
		}
		sv, svOK := ParseSemver(effVer)
		if !svOK || !MatchesContractEpoch(contractID, sv) {
			plan.Candidates = append(plan.Candidates, CandidateTrace{
				ID: desc.ID, Status: "skipped", Reason: "invalid-contract-version", ContractVersion: effVer, Transport: desc.Transport, Priority: desc.Priority,
			})
			continue
		}
		if !desc.IsEnabled() {
			plan.Candidates = append(plan.Candidates, CandidateTrace{
				ID: desc.ID, Status: "skipped", Reason: "disabled-in-descriptor", ContractVersion: effVer, Transport: desc.Transport, Priority: desc.Priority,
			})
			continue
		}
		if disabledSet[desc.ID] {
			plan.Candidates = append(plan.Candidates, CandidateTrace{
				ID: desc.ID, Status: "skipped", Reason: "disabled-by-binding", ContractVersion: effVer, Transport: desc.Transport, Priority: desc.Priority,
			})
			continue
		}
		rangeFail := false
		for _, r := range activeRanges {
			if !SatisfiesRange(effVer, r) {
				plan.Candidates = append(plan.Candidates, CandidateTrace{
					ID: desc.ID, Status: "skipped", Reason: "version-mismatch", ContractVersion: effVer, Transport: desc.Transport, Priority: desc.Priority,
				})
				rangeFail = true
				break
			}
		}
		if rangeFail {
			continue
		}
		if desc.Transport == "exec" || desc.Transport == "ipc" || desc.Transport == "hybrid" {
			perm := CheckDescriptorPermissions(file)
			if !perm.OK {
				plan.Candidates = append(plan.Candidates, CandidateTrace{
					ID: desc.ID, Status: "skipped", Reason: perm.Reason, ContractVersion: effVer, Transport: desc.Transport, Priority: desc.Priority,
				})
				continue
			}
		}
		if len(opts.RequiredFeatures) > 0 && len(desc.Features) > 0 {
			missing := false
			for _, rf := range opts.RequiredFeatures {
				if !slices.Contains(desc.Features, rf) {
					missing = true
					break
				}
			}
			if missing {
				plan.Candidates = append(plan.Candidates, CandidateTrace{
					ID: desc.ID, Status: "skipped", Reason: "missing-feature", ContractVersion: effVer, Transport: desc.Transport, Priority: desc.Priority,
				})
				continue
			}
		}
		plan.Candidates = append(plan.Candidates, CandidateTrace{
			ID: desc.ID, Status: "eligible", ContractVersion: effVer, Transport: desc.Transport, Priority: desc.Priority,
		})
		eligible = append(eligible, SelectedProvider{
			Descriptor:      desc,
			File:            file,
			ContractVersion: effVer,
		})
	}

	if len(eligible) == 0 {
		plan.Tier = TierFallback
		plan.Directive = "no-eligible-providers"
		return plan
	}

	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].Descriptor.Priority != eligible[j].Descriptor.Priority {
			return eligible[i].Descriptor.Priority > eligible[j].Descriptor.Priority
		}
		return eligible[i].Descriptor.ID < eligible[j].Descriptor.ID
	})

	if envVal != "" {
		for _, sp := range eligible {
			if sp.Descriptor.ID == envVal {
				plan.Tier = TierEnv
				plan.Directive = envVal
				plan.Selected = []SelectedProvider{sp}
				return plan
			}
		}
	}

	orderList := userBind.Order
	if len(wsBind.Order) > 0 {
		orderList = wsBind.Order
	}
	if len(orderList) > 0 {
		orderRank := make(map[string]int, len(orderList))
		for idx, id := range orderList {
			orderRank[id] = idx
		}
		sort.SliceStable(eligible, func(i, j int) bool {
			ri, oki := orderRank[eligible[i].Descriptor.ID]
			rj, okj := orderRank[eligible[j].Descriptor.ID]
			if oki && okj {
				return ri < rj
			}
			if oki != okj {
				return oki
			}
			return false
		})
		if len(wsBind.Order) > 0 {
			plan.Tier = TierWorkspace
		} else {
			plan.Tier = TierUserBinding
		}
		plan.Directive = "ordered"
	}

	if wsBind.Provider != "" && wsBind.Provider != "auto" {
		for _, sp := range eligible {
			if sp.Descriptor.ID == wsBind.Provider {
				plan.Tier = TierWorkspace
				plan.Directive = wsBind.Provider
				plan.Selected = []SelectedProvider{sp}
				return plan
			}
		}
	}
	for _, pref := range wsBind.Preferred {
		for _, sp := range eligible {
			if sp.Descriptor.ID == pref {
				plan.Tier = TierWorkspace
				plan.Directive = pref
				plan.Selected = []SelectedProvider{sp}
				return plan
			}
		}
	}
	if userBind.Provider != "" && userBind.Provider != "auto" {
		for _, sp := range eligible {
			if sp.Descriptor.ID == userBind.Provider {
				plan.Tier = TierUserBinding
				plan.Directive = userBind.Provider
				plan.Selected = []SelectedProvider{sp}
				return plan
			}
		}
	}
	for _, pref := range userBind.Preferred {
		for _, sp := range eligible {
			if sp.Descriptor.ID == pref {
				plan.Tier = TierUserBinding
				plan.Directive = pref
				plan.Selected = []SelectedProvider{sp}
				return plan
			}
		}
	}

	plan.Selected = eligible
	return plan
}

func (c *Container) invokeSelected(ctx context.Context, sp SelectedProvider, op string, paramsRaw json.RawMessage, opts InvokeOptions) (RawWireResponse, string) {
	desc := sp.Descriptor
	route := []string{desc.Transport}
	if desc.Transport == "hybrid" {
		if r, ok := desc.OpRouting[op]; ok && len(r) > 0 {
			route = r
		} else {
			route = nil
			if desc.Transports != nil {
				if desc.Transports.IPC != nil {
					route = append(route, "ipc")
				}
				if desc.Transports.State != nil {
					route = append(route, "state")
				}
				if desc.Transports.Exec != nil {
					route = append(route, "exec")
				}
				if len(desc.Transports.Static) > 0 {
					route = append(route, "static")
				}
			}
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = c.defaultTimout
	}
	wsRoot := opts.WorkspaceRoot
	if wsRoot == "" {
		wsRoot = c.workspaceRoot
	}
	caller := opts.Caller
	if caller == "" {
		caller = c.caller
	}
	reqCtx := WireRequestContext{
		Caller:     caller,
		Workspace:  wsRoot,
		Harness:    opts.Harness,
		TraceID:    randomReqID(),
		DeadlineMs: int(timeout.Milliseconds()),
	}

	last := RawWireResponse{
		SPI:      SPIVersion,
		OK:       false,
		Provider: desc.ID,
		Error:    &WireError{Code: ErrUnavailable, Message: "no configured transport", Retryable: true},
	}

	for _, kind := range route {
		drv := c.drivers[kind]
		if drv == nil {
			last.Error = &WireError{Code: ErrUnavailable, Message: "unsupported transport " + kind}
			continue
		}
		if drv.RequiresStrictPermissions() && sp.File != "" {
			if perm := CheckDescriptorPermissions(sp.File); !perm.OK {
				last.Error = &WireError{Code: ErrPermissionDenied, Message: perm.Reason}
				return last, ""
			}
		}
		resp := drv.Invoke(ctx, TransportInvokeInput{
			Descriptor: desc,
			Op:         op,
			Params:     paramsRaw,
			Context:    reqCtx,
			Env:        c.env,
			Timeout:    timeout,
		})
		if resp.OK {
			if resp.Provider == "" {
				resp.Provider = desc.ID
			}
			return resp, kind
		}
		last = resp
		if messagingWrite(desc.Contract, op) && !resp.beforeDispatch && (kind != "ipc" || resp.Error == nil || resp.Error.Code != errSessionMismatch) {
			// The other end may already have committed this submission. Neither
			// callers nor the hybrid router should replay it automatically.
			if resp.Error == nil {
				last.Error = &WireError{Code: ErrUnavailable, Message: "messaging write outcome unknown"}
			} else if resp.Error.Retryable {
				err := *resp.Error
				err.Retryable = false
				last.Error = &err
			}
			break
		}
		if resp.Error != nil && (resp.Error.Code == ErrInvalidParams || resp.Error.Code == ErrPermissionDenied) {
			break
		}
	}
	return last, ""
}

// InvokeSingleton resolves the winning provider for a singleton contract and executes op with typed params/result.
func InvokeSingleton[TParams any, TResult any](
	ctx context.Context,
	c *Container,
	contractID, op string,
	params TParams,
	opts InvokeOptions,
) (InvokeResult[TResult], error) {
	var zero InvokeResult[TResult]
	if c == nil {
		return zero, fmt.Errorf("spi container is nil")
	}
	plan := c.ResolveCandidates(contractID, ResolveOptions{
		ContractRange:    opts.ContractRange,
		RequiredFeatures: opts.RequiredFeatures,
		WorkspaceRoot:    opts.WorkspaceRoot,
	})
	result, _, err := invokeResolved[TParams, TResult](ctx, c, plan, op, params, opts)
	return result, err
}

// invokeResolved returns the descriptor that actually answered, which may
// differ from the first candidate. Follow-up calls can reuse that selection
// without rediscovering providers or trusting a response-supplied identity.
func invokeResolved[TParams any, TResult any](
	ctx context.Context, c *Container, plan ResolutionPlan, op string, params TParams, opts InvokeOptions,
) (InvokeResult[TResult], *SelectedProvider, error) {
	contractID := plan.Contract
	if len(plan.Selected) == 0 {
		return InvokeResult[TResult]{
			OK:   false,
			Tier: plan.Tier,
			Error: &WireError{
				Code:      ErrUnavailable,
				Message:   "no eligible SPI provider for " + contractID,
				Retryable: true,
			},
		}, nil, nil
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		return InvokeResult[TResult]{}, nil, err
	}
	var lastErr *WireError
	for i, sp := range plan.Selected {
		resp, usedTransport := c.invokeSelected(ctx, sp, op, rawParams, opts)
		if resp.OK {
			var decoded TResult
			if len(resp.Result) > 0 {
				if uErr := json.Unmarshal(resp.Result, &decoded); uErr != nil {
					lastErr = &WireError{Code: ErrSchemaMismatch, Message: uErr.Error()}
					if messagingWrite(contractID, op) {
						break
					}
					continue
				}
			}
			return InvokeResult[TResult]{
				OK:              true,
				Provider:        sp.Descriptor.ID,
				ContractVersion: sp.ContractVersion,
				Transport:       usedTransport,
				Tier:            plan.Tier,
				Result:          decoded,
			}, &plan.Selected[i], nil
		}
		lastErr = resp.Error
		if messagingWrite(contractID, op) || (lastErr != nil && lastErr.Code == ErrPermissionDenied) {
			break
		}
	}
	return InvokeResult[TResult]{
		OK:    false,
		Tier:  plan.Tier,
		Error: lastErr,
	}, nil, nil
}

// InvokeCollection invokes every eligible provider for a collection contract, isolating faults per provider.
func InvokeCollection[TParams any, TResult any](
	ctx context.Context,
	c *Container,
	contractID, op string,
	params TParams,
	opts InvokeOptions,
) ([]InvokeResult[TResult], error) {
	if c == nil {
		return nil, fmt.Errorf("spi container is nil")
	}
	plan := c.ResolveCandidates(contractID, ResolveOptions{
		ContractRange:    opts.ContractRange,
		RequiredFeatures: opts.RequiredFeatures,
		WorkspaceRoot:    opts.WorkspaceRoot,
	})
	if len(plan.Selected) == 0 {
		return nil, nil
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	results := make([]InvokeResult[TResult], 0, len(plan.Selected))
	for _, sp := range plan.Selected {
		resp, usedTransport := c.invokeSelected(ctx, sp, op, rawParams, opts)
		if resp.OK {
			var decoded TResult
			if len(resp.Result) > 0 {
				if uErr := json.Unmarshal(resp.Result, &decoded); uErr != nil {
					results = append(results, InvokeResult[TResult]{
						OK:       false,
						Provider: sp.Descriptor.ID,
						Tier:     plan.Tier,
						Error:    &WireError{Code: ErrSchemaMismatch, Message: uErr.Error()},
					})
					continue
				}
			}
			results = append(results, InvokeResult[TResult]{
				OK:              true,
				Provider:        sp.Descriptor.ID,
				ContractVersion: sp.ContractVersion,
				Transport:       usedTransport,
				Tier:            plan.Tier,
				Result:          decoded,
			})
		} else {
			results = append(results, InvokeResult[TResult]{
				OK:       false,
				Provider: sp.Descriptor.ID,
				Tier:     plan.Tier,
				Error:    resp.Error,
			})
		}
	}
	return results, nil
}

// InvokePipeline executes an ordered middleware chain (GoF Chain of Responsibility) with fail-fast/fail-closed semantics.
func InvokePipeline[TParams any, TResult any](
	ctx context.Context,
	c *Container,
	contractID, op string,
	params TParams,
	opts PipelineOptions[TResult],
) (PipelineResult[TResult], error) {
	var out PipelineResult[TResult]
	if c == nil {
		return out, fmt.Errorf("spi container is nil")
	}
	plan := c.ResolveCandidates(contractID, ResolveOptions{
		ContractRange:    opts.ContractRange,
		RequiredFeatures: opts.RequiredFeatures,
		WorkspaceRoot:    opts.WorkspaceRoot,
	})
	return invokeResolvedPipeline(ctx, c, plan, op, params, opts)
}

// Evaluate exactly the plan inspected by the consumer. Re-resolving here could
// run a different set of providers during a descriptor or binding update.
func invokeResolvedPipeline[TParams any, TResult any](
	ctx context.Context,
	c *Container,
	plan ResolutionPlan,
	op string,
	params TParams,
	opts PipelineOptions[TResult],
) (PipelineResult[TResult], error) {
	var out PipelineResult[TResult]
	out.Tier = plan.Tier
	if len(plan.Selected) == 0 {
		return out, nil
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		return out, err
	}
	out.OK = true
	for _, sp := range plan.Selected {
		resp, _ := c.invokeSelected(ctx, sp, op, rawParams, opts.InvokeOptions)
		var decoded TResult
		if resp.OK {
			var err error
			if opts.DecodeResultFn != nil {
				decoded, err = opts.DecodeResultFn(resp.Result)
			} else if len(resp.Result) > 0 {
				err = json.Unmarshal(resp.Result, &decoded)
			}
			if err != nil {
				resp.OK = false
				resp.Error = &WireError{Code: ErrSchemaMismatch, Message: err.Error()}
			}
		}
		if !resp.OK {
			stageRes := PipelineStageResult[TResult]{
				Provider: sp.Descriptor.ID,
				OK:       false,
				Error:    resp.Error,
			}
			if opts.IgnoreErrorFn != nil && opts.IgnoreErrorFn(resp.Error) {
				out.Stages = append(out.Stages, stageRes)
				continue
			}
			if opts.OnStageErrFn != nil {
				stageRes.Result = opts.OnStageErrFn(sp.Descriptor.ID, resp.Error)
				out.Final = stageRes.Result
			}
			out.Stages = append(out.Stages, stageRes)
			if opts.FailClosed {
				out.OK = false
				out.ShortCirc = true
				return out, nil
			}
			continue
		}
		out.Stages = append(out.Stages, PipelineStageResult[TResult]{
			Provider: sp.Descriptor.ID,
			OK:       true,
			Result:   decoded,
		})
		out.Final = decoded
		if opts.ShouldStopFn != nil && opts.ShouldStopFn(decoded) {
			out.ShortCirc = true
			return out, nil
		}
	}
	return out, nil
}

// --- Built-in Transport Drivers ---

// StaticTransportDriver reads static operation responses from descriptor JSON.
type StaticTransportDriver struct{}

func (d *StaticTransportDriver) Kind() string                    { return "static" }
func (d *StaticTransportDriver) RequiresStrictPermissions() bool { return false }
func (d *StaticTransportDriver) Invoke(_ context.Context, in TransportInvokeInput) RawWireResponse {
	rawStatic := in.Descriptor.Static
	if len(rawStatic) == 0 && in.Descriptor.Transports != nil {
		rawStatic = in.Descriptor.Transports.Static
	}
	if len(rawStatic) == 0 {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: "static transport not configured"}}
	}
	var opsMap map[string]json.RawMessage
	if err := json.Unmarshal(rawStatic, &opsMap); err != nil {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrSchemaMismatch, Message: err.Error()}}
	}
	if opRaw, ok := opsMap[in.Op]; ok {
		return RawWireResponse{SPI: SPIVersion, OK: true, Provider: in.Descriptor.ID, Result: opRaw}
	}
	if in.Descriptor.Contract == ContractHarnessDiscovery {
		if detectRaw, ok := opsMap["detect"]; ok {
			var det DiscoveryDetectResult
			if json.Unmarshal(detectRaw, &det) == nil {
				if in.Op == "resolve-homes" {
					homes := make(map[string]string)
					for id, h := range det.Harnesses {
						if h.ConfigDir != nil && *h.ConfigDir != "" {
							homes[id] = ExpandTilde(*h.ConfigDir, in.Env)
						}
					}
					resBytes, _ := json.Marshal(DiscoveryResolveHomesResult{Homes: homes, UpdatedAt: det.UpdatedAt})
					return RawWireResponse{SPI: SPIVersion, OK: true, Provider: in.Descriptor.ID, Result: resBytes}
				}
			}
		}
	}
	return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnsupportedOp, Message: "unsupported static op " + in.Op}}
}

// StateTransportDriver reads atomic state-projection JSON files.
type StateTransportDriver struct{}

func (d *StateTransportDriver) Kind() string                    { return "state" }
func (d *StateTransportDriver) RequiresStrictPermissions() bool { return false }
func (d *StateTransportDriver) Invoke(_ context.Context, in TransportInvokeInput) RawWireResponse {
	cfg := in.Descriptor.State
	if cfg == nil && in.Descriptor.Transports != nil {
		cfg = in.Descriptor.Transports.State
	}
	if cfg == nil || cfg.RegistryFile == "" {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: "state transport not configured"}}
	}
	regFile := ExpandTilde(cfg.RegistryFile, in.Env)
	raw, err := os.ReadFile(regFile)
	if err != nil {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: err.Error(), Retryable: true}}
	}
	if cfg.MaxStalenessMs > 0 {
		if st, sErr := os.Stat(regFile); sErr == nil {
			if time.Since(st.ModTime()).Milliseconds() > cfg.MaxStalenessMs && in.Descriptor.Transport == "hybrid" {
				return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: "state file stale", Retryable: true}}
			}
		}
	}
	if in.Descriptor.Contract == ContractHarnessDiscovery {
		var reg DiscoveryDetectResult
		if err := json.Unmarshal(raw, &reg); err != nil {
			return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrInternal, Message: err.Error()}}
		}
		for k, h := range reg.Harnesses {
			if h.ConfigDir != nil {
				expanded := ExpandTilde(*h.ConfigDir, in.Env)
				h.ConfigDir = &expanded
				reg.Harnesses[k] = h
			}
		}
		switch in.Op {
		case "detect":
			var p DiscoveryDetectParams
			_ = json.Unmarshal(in.Params, &p)
			if p.Scope == "project" && p.RepoRoot != nil && *p.RepoRoot != "" && cfg.WorkspacesDir != "" {
				wsFile := filepath.Join(ExpandTilde(cfg.WorkspacesDir, in.Env), workspaceHash(*p.RepoRoot)+".json")
				if wsReg, ok := readTypedJSON[DiscoveryDetectResult](wsFile); ok {
					for _, id := range wsReg.DetectedIDs {
						if !slices.Contains(reg.DetectedIDs, id) {
							reg.DetectedIDs = append(reg.DetectedIDs, id)
						}
					}
					if reg.Harnesses == nil {
						reg.Harnesses = make(map[string]DiscoveredHarness)
					}
					for k, wh := range wsReg.Harnesses {
						if wh.ConfigDir != nil {
							expanded := ExpandTilde(*wh.ConfigDir, in.Env)
							wh.ConfigDir = &expanded
						}
						reg.Harnesses[k] = wh
					}
				}
			}
			outBytes, _ := json.Marshal(reg)
			return RawWireResponse{SPI: SPIVersion, OK: true, Provider: in.Descriptor.ID, Result: outBytes}
		case "resolve-homes":
			homes := make(map[string]string)
			for k, h := range reg.Harnesses {
				if h.ConfigDir != nil && *h.ConfigDir != "" {
					homes[k] = *h.ConfigDir
				}
			}
			outBytes, _ := json.Marshal(DiscoveryResolveHomesResult{Homes: homes, UpdatedAt: reg.UpdatedAt})
			return RawWireResponse{SPI: SPIVersion, OK: true, Provider: in.Descriptor.ID, Result: outBytes}
		}
	}
	var opsMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &opsMap); err == nil {
		if opRaw, ok := opsMap[in.Op]; ok {
			return RawWireResponse{SPI: SPIVersion, OK: true, Provider: in.Descriptor.ID, Result: opRaw}
		}
	}
	return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnsupportedOp, Message: "state transport does not support " + in.Op}}
}

// ExecTransportDriver executes an external command over stdio NDJSON.
type ExecTransportDriver struct{}

func (d *ExecTransportDriver) Kind() string                    { return "exec" }
func (d *ExecTransportDriver) RequiresStrictPermissions() bool { return true }
func (d *ExecTransportDriver) Invoke(ctx context.Context, in TransportInvokeInput) RawWireResponse {
	cfg := in.Descriptor.Exec
	if cfg == nil && in.Descriptor.Transports != nil {
		cfg = in.Descriptor.Transports.Exec
	}
	if cfg == nil || strings.TrimSpace(cfg.Command) == "" {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: "exec transport not configured"}}
	}
	timeout := in.Timeout
	if cfg.TimeoutMs > 0 {
		timeout = time.Duration(cfg.TimeoutMs) * time.Millisecond
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	reqEnv := WireRequestEnvelope{
		SPI:             SPIVersion,
		ID:              randomReqID(),
		Contract:        in.Descriptor.Contract,
		ContractVersion: in.Descriptor.ContractVersion,
		Op:              in.Op,
		Params:          in.Params,
		Context:         in.Context,
	}
	reqBytes, err := json.Marshal(reqEnv)
	if err != nil {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrInternal, Message: err.Error()}}
	}

	command := ExpandTilde(cfg.Command, in.Env)
	var envSlice []string
	merged := make(map[string]string, len(in.Env)+len(cfg.Env)+1)
	for k, v := range in.Env {
		merged[k] = v
	}
	for k, v := range cfg.Env {
		merged[k] = v
	}
	merged["HARNESS_SPI_VERSION"] = SPIVersion
	// A local IPC binding belongs only to the socket conversation.
	delete(merged, bindingEnv)
	for k, v := range merged {
		envSlice = append(envSlice, k+"="+v)
	}
	if cfg.Pool && in.Env["HARNESS_SPI_EXEC_POOL"] != "0" {
		sort.Strings(envSlice)
		worker := exec.Command(command, cfg.Args...)
		worker.Env = envSlice
		return providerWorkers.invoke(callCtx, worker, in, reqEnv, reqBytes, cfg.KeepAliveMs)
	}
	cmd := exec.CommandContext(callCtx, command, cfg.Args...)
	cmd.Env = envSlice
	cmd.Stdin = bytes.NewReader(append(reqBytes, '\n'))
	// A grandchild may keep the pipes open after the provider is killed.
	cmd.WaitDelay = 500 * time.Millisecond
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if runErr := cmd.Run(); runErr != nil {
		if callCtx.Err() == context.DeadlineExceeded {
			return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrTimeout, Message: "exec provider timed out", Retryable: true}}
		}
		if stdout.Len() == 0 {
			return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: fmt.Sprintf("exec failed: %v (%s)", runErr, strings.TrimSpace(stderr.String())), Retryable: true}}
		}
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	lastLine := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			lastLine = t
			break
		}
	}
	if lastLine == "" {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrInternal, Message: "empty response from exec provider"}}
	}
	if in.Descriptor.Contract == ContractDLPSanitizer || in.Descriptor.Contract == ContractAgentMessaging {
		if response, ok := validExecResponse([]byte(lastLine), reqEnv, in.Descriptor.ID); ok {
			return response
		}
		return RawWireResponse{SPI: SPIVersion, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrSchemaMismatch, Message: "invalid or uncorrelated exec provider response"}}
	}
	var resp RawWireResponse
	if uErr := json.Unmarshal([]byte(lastLine), &resp); uErr != nil {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrSchemaMismatch, Message: uErr.Error()}}
	}
	return resp
}

// UnixIPCTransportDriver connects to a Unix domain socket speaking NDJSON SPI v0.2.
type UnixIPCTransportDriver struct{}

func (d *UnixIPCTransportDriver) Kind() string                    { return "ipc" }
func (d *UnixIPCTransportDriver) RequiresStrictPermissions() bool { return true }
func (d *UnixIPCTransportDriver) Invoke(ctx context.Context, in TransportInvokeInput) RawWireResponse {
	cfg := in.Descriptor.IPC
	if cfg == nil && in.Descriptor.Transports != nil {
		cfg = in.Descriptor.Transports.IPC
	}
	if cfg == nil || cfg.Protocol != "unix" || strings.TrimSpace(cfg.SocketPath) == "" {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: "unix ipc transport not configured"}}
	}
	timeout := in.Timeout
	if cfg.TimeoutMs > 0 {
		timeout = time.Duration(cfg.TimeoutMs) * time.Millisecond
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	sockPath := ExpandTilde(cfg.SocketPath, in.Env)
	if cfg.SessionBound {
		path, err := SessionSocket(sockPath, in.Env)
		if err != nil {
			return RawWireResponse{beforeDispatch: true, SPI: SPIVersion, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: err.Error()}}
		}
		sockPath = path
		signSessionRequest(&in)
	} else if in.Descriptor.Contract == ContractAgentMessaging {
		return RawWireResponse{beforeDispatch: true, SPI: SPIVersion, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: "unbound messaging IPC is disabled"}}
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return RawWireResponse{beforeDispatch: true, SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: err.Error(), Retryable: true}}
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	reqEnv := WireRequestEnvelope{
		SPI:             SPIVersion,
		ID:              randomReqID(),
		Contract:        in.Descriptor.Contract,
		ContractVersion: in.Descriptor.ContractVersion,
		Op:              in.Op,
		Params:          in.Params,
		Context:         in.Context,
	}
	reqBytes, err := json.Marshal(reqEnv)
	if err != nil {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrInternal, Message: err.Error()}}
	}
	if _, wErr := conn.Write(append(reqBytes, '\n')); wErr != nil {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: wErr.Error(), Retryable: true}}
	}
	reader := bufio.NewReader(conn)
	line, rErr := reader.ReadBytes('\n')
	if rErr != nil && len(line) == 0 {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrUnavailable, Message: rErr.Error(), Retryable: true}}
	}
	var resp RawWireResponse
	if uErr := json.Unmarshal(bytes.TrimSpace(line), &resp); uErr != nil {
		return RawWireResponse{SPI: SPIVersion, OK: false, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrSchemaMismatch, Message: uErr.Error()}}
	}
	if cfg.SessionBound && (resp.ID != reqEnv.ID || resp.SPI != SPIVersion) {
		return RawWireResponse{SPI: SPIVersion, Provider: in.Descriptor.ID, Error: &WireError{Code: ErrSchemaMismatch, Message: "IPC response did not match request"}}
	}
	return resp
}
