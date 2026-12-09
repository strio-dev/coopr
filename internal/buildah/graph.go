package buildah

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/platforms"
	"github.com/moby/buildkit/solver"
	"github.com/moby/buildkit/util/entitlements"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/coopr/api"
	"github.com/strio-dev/coopr/internal/buildcontext"
	"github.com/strio-dev/coopr/internal/definition"
	"github.com/strio-dev/coopr/internal/imageconfig"
	"github.com/strio-dev/coopr/internal/oci"
	"github.com/strio-dev/coopr/internal/planner"

	upstream "go.podman.io/buildah"
	"go.podman.io/buildah/define"
	buildahdocker "go.podman.io/buildah/docker"
	"go.podman.io/buildah/pkg/parse"
	"go.podman.io/buildah/pkg/sourcepolicy"
	nettypes "go.podman.io/common/libnetwork/types"
	"go.podman.io/image/v5/types"
	"go.podman.io/storage"
	"go.podman.io/storage/pkg/system"
)

// BuildPlan executes the selected standalone container stage closure directly
// through Buildah, including component calls and dependencies on earlier
// stages or resolved images.
func BuildPlan(ctx context.Context, plan *planner.Plan, options PlanOptions) (result Result, retErr error) {
	var awaitErr error
	plan, awaitErr = plan.AwaitComponentReturns()
	if awaitErr != nil {
		return Result{}, awaitErr
	}
	if options.JobID != "" && !validWorkerJobID(options.JobID) {
		return Result{}, errors.New("invalid supervised build job ID")
	}
	stages, outputID, err := validateStandaloneGraph(plan)
	if err != nil {
		return Result{}, err
	}
	options, err = normalizePlanOptions(options)
	if err != nil {
		return Result{}, err
	}
	if options.SourceDateEpochOverride != nil {
		options.SourceDateEpoch = options.SourceDateEpochOverride
	} else {
		options.SourceDateEpoch = plan.SourceDateEpoch
	}
	if err := validateTimestampOptions(options.Timestamp, options.SourceDateEpoch, options.RewriteTimestamp); err != nil {
		return Result{}, err
	}
	for _, input := range plan.Inputs {
		if input.Kind != "image" || options.Resolver != nil {
			continue
		}
		if prefix, _, _ := strings.Cut(input.Reference, ":"); prefix == "oci" || prefix == "oci-archive" || prefix == "docker-archive" || prefix == "dir" || prefix == "containers-storage" || prefix == "docker-daemon" || prefix == "atomic" {
			continue
		}
		selected := false
		for key, source := range options.ResolvedBases {
			if key.Reference == input.Reference && (source.ImageID != "" || source.Artifact) {
				selected = true
				break
			}
		}
		if selected {
			continue
		}
		for _, stage := range stages {
			if stage.Source == input.Reference {
				return Result{}, fmt.Errorf("external image %q requires a Coopr image resolver", input.Reference)
			}
			for _, operation := range stage.Operations {
				for _, reference := range operationStageReferences(operation) {
					if reference.source == input.Reference {
						return Result{}, fmt.Errorf("external image %q requires a Coopr image resolver", input.Reference)
					}
				}
			}
		}
	}
	if err := validateBuildInputs(options.Store, options.ContextDir, options.Output); err != nil {
		return Result{}, err
	}
	activity, err := acquirePlanActivity(ctx, options)
	if err != nil {
		return Result{}, fmt.Errorf("acquire build store activity lease: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, activity.Close()) }()
	return executePlanGraph(ctx, plan, options, stages, outputID, nil, nil)
}

type stageObserver func(storage.Store, planner.Stage, string, *imageconfig.Config, *PackageRootMetadata) error

type stageState struct {
	graphEndpoint  *instructionVertex
	retainsCaller  bool
	baseImageID    string
	root           *PackageRootMetadata
	storageImageID string
	manifestDigest digest.Digest
	config         *imageconfig.Config
}

// graphExecutor owns resources and memoized inputs shared by one top-level
// build and any component graphs it invokes recursively. Stage images and
// aliases remain graph-local because stage IDs are only unique within a plan.
type graphExecutor struct {
	instructionSolver         *instructionSolver
	ownsInstructionSolver     bool
	componentReturnHandler    componentReturnHandler
	componentSelectionHandler componentSelectionHandler
	baseSelectionHandler      baseSelectionHandler
	options                   PlanOptions
	sourcePolicy              *sourcepolicy.Policy
	progress                  io.Writer
	isolation                 define.Isolation
	capabilities              []string
	storeLease                *storeLease
	store                     storage.Store
	network                   nettypes.ContainerNetwork
	system                    *types.SystemContext
	resolvedBases             map[ResolvedBaseKey]ResolvedImageSource
	replannedBaseDelta        func() map[ResolvedBaseKey]ResolvedImageSource
	packageImport             *ComponentPackageImporter
	componentCache            *componentCache
	instructionPortableCache  *portableInstructionCache
	activeComponents          map[digest.Digest]bool
	resolvedComponents        map[string]*componentResolutionState
	componentPins             map[string]string
	componentSources          map[string]string
	componentSelections       map[string]oci.ComponentSelection
	resolveComponent          func(context.Context, ComponentPlanRequest) (*ResolvedComponentPlan, error)
	zeroLayerBases            map[digest.Digest]stageState
	instructionRuntime        string
	instructionRuntimeErr     error
	runtimeCacheWarning       sync.Once
	nextBuilderID             uint64
	sharedBuilderCounter      *uint64
	activeLocalComponents     map[string]bool
	allowedEntitlements       entitlements.Set
	stageRelayMu              sync.Mutex
}

func (executor *graphExecutor) nativeBuilder(builder *upstream.Builder, options upstream.BuilderOptions) nativeBuilder {
	controls := executor.options.RunControls
	return nativeBuilder{
		Builder: builder, systemContext: options.SystemContext, isolation: options.Isolation,
		registryOptions:  executor.options.registrySettings(),
		executableOrigin: executor.options.executableOrigin,
		runtime:          effectiveRuntime(executor.options.Runtime, controls), runtimeArgs: slices.Clone(controls.RuntimeFlags),
		secretSpecs: executor.options.Secrets, sshSpecs: executor.options.SSH,
		cgroupManager: controls.CgroupManager, cgroupManagerSet: controls.CgroupManagerSet,
		compatVolumes: executor.options.Lifecycle.CompatVolumes,
		noLayers:      executor.options.Lifecycle.NoLayers,
		runControls:   controls,
	}
}

func newGraphExecutor(ctx context.Context, options PlanOptions) (*graphExecutor, error) {
	sourcePolicy := options.SourcePolicy
	var err error
	if sourcePolicy == nil {
		sourcePolicy, err = loadSourcePolicy(options.SourcePolicyFile)
	}
	if err != nil {
		return nil, err
	}
	options.SourcePolicy = sourcePolicy
	options, err = normalizePlanOptions(options)
	if err != nil {
		return nil, err
	}
	if err := ConfigureRuntimeConfig(options.RunControls); err != nil {
		return nil, err
	}
	allowed, err := allowedEntitlements(options.Allow)
	if err != nil {
		return nil, err
	}
	format, err := normalizedOutputFormat(options.Output.Format)
	if err != nil {
		return nil, err
	}
	options.Output.Format = format
	isolation, err := parse.IsolationOption(options.Isolation)
	if err != nil {
		return nil, fmt.Errorf("select Buildah isolation: %w", err)
	}
	lease, err := acquireStore(options.Store)
	if err != nil {
		return nil, fmt.Errorf("open isolated containers/storage: %w", err)
	}
	network, err := newNetworkInterfaceWithControls(lease.store, options.RunControls)
	if err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	system := options.SystemContext
	if system == nil {
		system = &types.SystemContext{BigFilesTemporaryDir: os.TempDir()}
	}
	resolvedBases := make(map[ResolvedBaseKey]ResolvedImageSource, len(options.ResolvedBases))
	for key, resolved := range options.ResolvedBases {
		resolved.ConfigData = slices.Clone(resolved.ConfigData)
		resolvedBases[key] = resolved
	}
	executor := &graphExecutor{
		options: options, sourcePolicy: sourcePolicy, isolation: isolation, capabilities: rootCapabilities(),
		progress:   os.Stderr,
		storeLease: lease, store: lease.store, network: network, system: system,
		resolvedBases:         resolvedBases,
		replannedBaseDelta:    options.ReplannedBaseDelta,
		activeComponents:      make(map[digest.Digest]bool),
		resolvedComponents:    make(map[string]*componentResolutionState),
		resolveComponent:      ResolveComponentPlan,
		zeroLayerBases:        make(map[digest.Digest]stageState),
		activeLocalComponents: make(map[string]bool),
		allowedEntitlements:   allowed,
	}
	if parent := options.componentParent; parent != nil {
		executor.sharedBuilderCounter = parent.sharedBuilderCounter
		if executor.sharedBuilderCounter == nil {
			executor.sharedBuilderCounter = &parent.nextBuilderID
		}
		executor.activeLocalComponents = parent.activeLocalComponents
		executor.activeComponents = parent.activeComponents
		executor.resolvedComponents = parent.resolvedComponents
		executor.componentPins = parent.componentPins
		executor.componentSources = parent.componentSources
		executor.componentSelections = parent.componentSelections
	}
	executor.instructionRuntime, executor.instructionRuntimeErr = instructionRuntimeIdentity(effectiveRuntime(options.Runtime, options.RunControls))
	if options.Resolver != nil {
		executor.packageImport, err = NewComponentPackageImporter(options.Resolver, lease.store, system, os.TempDir())
		if err != nil {
			return nil, errors.Join(err, lease.Close())
		}
	}
	executor.componentCache, err = newComponentCache(ctx, options)
	if err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	executor.instructionPortableCache, err = newPortableInstructionCache(ctx, options)
	if err != nil {
		return nil, errors.Join(err, executor.componentCache.close(), lease.Close())
	}
	if parent := options.componentParent; parent != nil && parent.instructionSolver != nil {
		executor.instructionSolver = parent.instructionSolver
	} else {
		executor.instructionSolver, err = newInstructionSolver(ctx, lease.store, options.CacheTTL)
		if err != nil {
			return nil, errors.Join(err, executor.componentCache.close(), executor.instructionPortableCache.close(), lease.Close())
		}
		executor.ownsInstructionSolver = true
		executor.instructionSolver.requireCacheHit = options.RequireCacheHit
		executor.instructionSolver.portable = newInstructionGraphPortable(executor, executor.instructionSolver)
	}
	return executor, nil
}

func (executor *graphExecutor) Close() error {
	if executor == nil || executor.storeLease == nil {
		return nil
	}
	var solverErr error
	if executor.ownsInstructionSolver {
		solverErr = executor.instructionSolver.close()
	}
	err := errors.Join(solverErr, executor.componentCache.close(), executor.instructionPortableCache.close(), executor.storeLease.Close())
	executor.storeLease = nil
	return err
}

func (executor *graphExecutor) builderContainerName(stageID string) string {
	if executor.options.JobID == "" {
		return ""
	}
	counter := executor.sharedBuilderCounter
	if counter == nil {
		counter = &executor.nextBuilderID
	}
	id := atomic.AddUint64(counter, 1)
	return "coopr-" + executor.options.JobID + "-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatUint(id, 10) + "-" + stageID
}

// executePlanGraph owns the direct Buildah stage lifecycle shared by standalone
// builds and component package publication. Stages must already be validated
// and ordered by the planner.
func executePlanGraph(ctx context.Context, plan *planner.Plan, options PlanOptions, stages []planner.Stage, imageOutputID string, observed map[string]bool, observe stageObserver) (result Result, retErr error) {
	ctx = withOperationProgress(ctx, options.Progress)
	options, cleanup, err := prepareBuildContext(ctx, plan, options)
	if err != nil {
		return Result{}, err
	}
	defer func() { retErr = cleanup(retErr) }()
	executor, err := newGraphExecutor(ctx, options)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		if closeErr := executor.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close containers/storage: %w", closeErr))
		}
	}()
	result, err = executor.executePlanGraph(ctx, plan, stages, imageOutputID, observed, observe, nil)
	if err == nil {
		var componentErr error
		if executor.componentCache != nil {
			componentErr = executor.componentCache.publish(ctx)
		}
		var graphErr error
		if executor.ownsInstructionSolver {
			graphErr = executor.instructionSolver.publishPortable(ctx)
		}
		err = errors.Join(componentErr, graphErr)
	}
	result.CacheStats = addCacheStats(cacheStats(executor.componentCache), portableInstructionCacheStats(executor.instructionPortableCache))
	if err == nil {
		err = ctx.Err()
	}
	return result, err
}

type graphBindings struct {
	delivery             *oci.ComponentDelivery
	observeManifest      func(string, digest.Digest, string, bool)
	observeGraphEndpoint func(string, *instructionVertex)
	caller               stageState
	packages             map[string]stageState
	bindPackages         func(context.Context, *planner.Plan) error
	cacheScope           CacheMountScope
	progressPrefix       string
	progressStageTotal   int
	replannedBaseDelta   func() map[ResolvedBaseKey]ResolvedImageSource
}

type preparedGraphStage struct {
	exports                      []api.FileExport
	graphEndpoint                *instructionVertex
	componentReturnHandler       componentReturnHandler
	componentSelectionHandler    componentSelectionHandler
	baseSelectionHandler         baseSelectionHandler
	retainsCaller                bool
	baseRoot                     *PackageRootMetadata
	preserveBaseImageAnnotations bool
	stage                        planner.Stage
	base                         string
	baseName                     string
	baseManifest                 digest.Digest
	logical                      *imageconfig.Config
	baseLogical                  *imageconfig.Config
	operations                   []planner.Operation
	cacheMountID                 CacheMountIDResolver
	cacheScope                   *CacheMountScope
	bound                        *stageState
	componentPins                map[string]string
	componentSources             map[string]string
	componentSelections          map[string]oci.ComponentSelection
	delivery                     *oci.ComponentDelivery
	activeComponents             map[digest.Digest]bool
	activeLocalComponents        map[string]bool
	progressPrefix               string
}

type executedGraphStage struct {
	state  stageState
	result Result
	root   *PackageRootMetadata
}

// executePlanGraph executes one graph while retaining executor-wide resources
// and resolved external bases for recursive component invocation.
func (executor *graphExecutor) executePlanGraph(ctx context.Context, plan *planner.Plan, stages []planner.Stage, imageOutputID string, observed map[string]bool, observe stageObserver, bindings *graphBindings) (result Result, retErr error) {
	fileExports := executor.options.Output.Exports
	if imageOutputID == "" {
		fileExports = nil // Component graphs do not own the caller's state selectors.
	}
	exportResults := skippedFileExports(fileExports, "requested state did not produce a filesystem")
	defer func() {
		if len(fileExports) != 0 {
			result.Exports = exportResults
		}
	}()
	mergeExports := func(stage string, captured []api.ExportResult) error {
		selected, indices := fileExportsForStage(fileExports, stage, imageOutputID)
		if len(captured) == 0 {
			return nil
		}
		if len(captured) != len(selected) {
			return errors.New("stage file export receipt count differs from request")
		}
		for i, receipt := range captured {
			if receipt.State != selected[i].State || receipt.Source != selected[i].Source || receipt.Destination != selected[i].Destination {
				return errors.New("stage file export receipt differs from request")
			}
			exportResults[indices[i]] = receipt
		}
		return nil
	}
	captureExports := func(stage, imageID string) error {
		if len(fileExports) == 0 {
			return nil
		}
		selected, _ := fileExportsForStage(fileExports, stage, imageOutputID)
		captured, err := exportImageFiles(ctx, executor.store, imageID, selected, timestampPolicyFromOptions(executor.options))
		return errors.Join(err, mergeExports(stage, captured))
	}
	stages, err := resolveAndValidateBuildNetwork(stages, executor.options.Network, executor.options.RunControls, executor.options.Isolation)
	if err != nil {
		return Result{}, err
	}
	restoreContexts, err := executor.materializePlanContexts(ctx, plan)
	if err != nil {
		return Result{}, err
	}
	restores := []func(){restoreContexts}
	defer func() {
		for index := len(restores) - 1; index >= 0; index-- {
			restores[index]()
		}
	}()
	images := make(map[string]stageState, len(stages))
	if executor.options.Lifecycle.NoLayers && !executor.options.Lifecycle.SaveStages {
		existing, err := executor.store.Images()
		if err != nil {
			return Result{}, err
		}
		original := make(map[string]bool, len(existing))
		for _, image := range existing {
			original[image.ID] = true
		}
		defer func() {
			borrowed := map[string]bool{}
			for _, base := range executor.resolvedBases {
				borrowed[base.ImageID] = true
			}
			if bindings != nil {
				borrowed[bindings.caller.storageImageID] = true
				for _, base := range bindings.packages {
					borrowed[base.storageImageID] = true
				}
			}
			removed := map[string]bool{}
			observedImages := map[string]bool{}
			for stageID, image := range images {
				if observed[stageID] {
					observedImages[image.storageImageID] = true
				}
			}
			for _, image := range images {
				id := image.storageImageID
				if id == "" || id == result.ImageID || observedImages[id] || original[id] || borrowed[id] || removed[id] {
					continue
				}
				current, err := executor.store.Image(id)
				if err != nil {
					retErr = errors.Join(retErr, err)
					continue
				}
				if len(current.Names) != 0 {
					continue
				}
				removed[id] = true
				_, err = executor.store.DeleteImage(id, true)
				if err != nil {
					retErr = errors.Join(retErr, fmt.Errorf("remove intermediate stage image %s: %w", id, err))
				}
			}
		}()
	}

	completed := make(map[string]bool, len(stages))
	running := make(map[string]bool, len(stages))
	finishedStages := make(map[string]executedGraphStage, len(stages))
	reported := make(map[string]bool, len(stages))
	parallelism := graphParallelism(executor.options.Jobs, len(stages))
	type stageCompletion struct {
		stageID string
		result  executedGraphStage
		err     error
	}
	graphCtx, cancelGraph := context.WithCancel(ctx)
	defer cancelGraph()
	declared, err := newDeclaredStageGraph(graphCtx, executor, plan, stages, imageOutputID, bindings, observe != nil)
	if err != nil {
		return Result{}, err
	}
	previousOptions := executor.options
	executor.options = declared.options
	defer func() {
		executor.options = previousOptions
		retErr = errors.Join(retErr, declared.close())
	}()
	type graphCompletion struct {
		stageID string
		vertex  *instructionVertex
		value   *instructionSolverResult
		err     error
	}
	graphResults := make(chan graphCompletion, len(stages))
	requested := map[string]bool{}
	for _, stage := range stages {
		if stage.ID == imageOutputID || observed[stage.ID] || observe != nil || executor.options.Lifecycle.BuildUnusedStages {
			requested[stage.ID] = true
		}
	}
	for _, export := range fileExports {
		if export.State != "" {
			if declared.vertices[export.State] == nil {
				return Result{}, fmt.Errorf("file export selects unknown stage %q", export.State)
			}
			requested[export.State] = true
		}
	}
	if len(requested) == 0 {
		return Result{}, errors.New("build graph has no requested output")
	}
	if executor.options.RequireCacheHit {
		for _, stage := range stages {
			if requested[stage.ID] && declared.vertices[stage.ID].ignore {
				return Result{}, fmt.Errorf("stage %s is ineligible for cache-only restoration", stage.ID)
			}
		}
	}
	rootCount := len(requested)
	startBuild := func(id string, builder solver.Builder) {
		vertex := declared.vertices[id]
		stage, _ := componentContinuationStage(stages, id)
		attributes := OperationProgress{Stage: executor.stageProgressPrefix(stage, bindings), Operation: 1, Instruction: "stage", Phase: "solve"}
		progress := executor.options.Progress
		go func() {
			solveCtx, finish := startOperationProgress(graphCtx, progress, attributes)
			value, err := executor.instructionSolver.build(solveCtx, vertex, builder)
			cache := ""
			if err == nil && vertex.source == nil && !vertex.executed.Load() {
				cache = "hit"
			}
			finish(cache, err)
			graphResults <- graphCompletion{stageID: id, vertex: vertex, value: value, err: err}
		}()
	}
	for id := range requested {
		startBuild(id, instructionBuilderFromContext(ctx))
	}
	pending := map[string]declaredStageRequest{}
	dispatched := map[string]declaredStageRequest{}
	results := make(chan stageCompletion, max(parallelism, len(stages)))
	controls := make(chan componentControlEvent)
	paused := make(map[string]componentControlEvent)
	inProcessStages := make(map[string]bool)
	revisions := make(map[string]uint64)
	activeCount := 0
	runningCount := 0
	originalPlan := plan
	defer func() {
		if originalPlan.Mode == planner.Publish {
			originalPlan.Component = plan.Component
			originalPlan.PackageArguments = plan.PackageArguments
		}
	}()

	drain := func(primaryStage string, primary error) error {
		cancelGraph()
		failures := make(map[string]error)
		if primary != nil {
			failures[primaryStage] = primary
		}
		for runningCount > 0 {
			completion := <-results
			delete(running, completion.stageID)
			runningCount--
			if completion.result.state.storageImageID != "" {
				images[completion.stageID] = completion.result.state
			}
			if request, ok := dispatched[completion.stageID]; ok {
				request.reply <- instructionExecReply{err: errors.Join(completion.err, graphCtx.Err())}
				delete(dispatched, completion.stageID)
			}
			if completion.err != nil {
				failures[completion.stageID] = errors.Join(failures[completion.stageID], completion.err)
			}
		}
		for rootCount > 0 {
			solved := <-graphResults
			if solved.err != nil {
				failures[solved.stageID] = errors.Join(failures[solved.stageID], solved.err)
			}
			rootCount--
		}
		return graphDrainError(ctx.Err(), stages, primaryStage, primary, failures)
	}
	reportCompleted := func() (Result, bool, error) {
		for _, stage := range stages {
			finished, exists := finishedStages[stage.ID]
			if !exists {
				if observe != nil {
					break
				}
				continue
			}
			if reported[stage.ID] {
				continue
			}
			if bindings != nil && bindings.observeManifest != nil {
				bindings.observeManifest(stage.ID, finished.state.manifestDigest, finished.state.baseImageID, finished.state.retainsCaller)
			}
			if bindings != nil && bindings.observeGraphEndpoint != nil {
				bindings.observeGraphEndpoint(stage.ID, finished.state.graphEndpoint)
			}
			if observe != nil && stage.Kind != "package-input" {
				if err := observe(executor.store, stage, finished.state.storageImageID, finished.state.config, finished.root); err != nil {
					return Result{}, false, fmt.Errorf("stage %s output: %w", stage.ID, err)
				}
			}
			if len(fileExports) != 0 && stage.ID != imageOutputID {
				if err := captureExports(stage.ID, finished.state.storageImageID); err != nil {
					return Result{}, false, err
				}
			}
			reported[stage.ID] = true
		}
		if rootCount != 0 || runningCount != 0 {
			return Result{}, false, nil
		}
		if imageOutputID == "" {
			return Result{}, true, nil
		}
		finished, exists := finishedStages[imageOutputID]
		if !exists {
			return Result{}, false, errors.New("selected output stage has no graph result")
		}
		if finished.result.Layout == "" {
			progress := stageProgress{writer: executor.progress, prefix: executor.options.ProgressPrefix}
			progress.cache(finished.state.storageImageID)
			outputStage, _ := componentContinuationStage(stages, imageOutputID)
			exportCtx, finish := startOperationProgress(graphCtx, executor.options.Progress, OperationProgress{Stage: executor.stageProgressPrefix(outputStage, bindings), Operation: 1, Instruction: "stage", Phase: "export"})
			if executor.options.Output.Path == "" {
				finished.result = Result{ImageID: finished.state.storageImageID, ManifestDigest: finished.state.manifestDigest.String()}
			} else {
				finished.result, err = exportStoredImageVariantRaw(exportCtx, executor.store, finished.state.storageImageID, executor.options.Output, executor.system, optionalDigest(finished.state.manifestDigest))
				if err == nil {
					policy := timestampPolicyFromOptions(executor.options)
					controls := effectiveOutputControls(executor.options.ImageControls, policy)
					err = oci.ConfigureLayoutCreatedAnnotation(exportCtx, finished.result.Layout, policy.createdEpoch(), controls.CreatedAnnotation)
				}
			}
			if err == nil {
				builderOptions, optionsErr := newBuilderOptionsWithHosts(finished.state.storageImageID, executor.isolation, executor.capabilities, executor.network, os.TempDir(), executor.options.Output.Format, executor.options.AddHosts, executor.options.RunControls)
				if optionsErr != nil {
					err = optionsErr
				} else {
					builderOptions.SystemContext = executor.system
					finished.result, err = executor.finalizeOutput(exportCtx, finished.result, finished.state.baseImageID, builderOptions, finished.state.config)
				}
			}
			finish("", err)
			if err != nil {
				return Result{}, false, err
			}
		}
		err = captureExports(imageOutputID, finished.result.ImageID)
		return finished.result, true, err
	}

	for {
		for _, stage := range stages {
			if componentInProcessActive(running, paused, inProcessStages) {
				break
			}
			event, ok := paused[stage.ID]
			if !ok || activeCount >= parallelism || !componentDependenciesComplete(stage, completed) {
				continue
			}
			if inProcessStages[stage.ID] && activeCount != 0 {
				continue
			}
			operations, err := componentContinuationOperations(plan.Mode, stage, executor.options, graphStageAliases(stages)[stage.ID], images)
			if err != nil {
				return Result{}, drain(stage.ID, err)
			}
			reply := componentReturnReply{Operations: operations, Revision: event.returned.Revision + 1, Aliases: graphStageAliases(stages)[stage.ID], Images: make(map[string]string)}
			if err := validateComponentReturnReply(*event.returned, reply); err != nil {
				return Result{}, drain(stage.ID, err)
			}
			for id, image := range images {
				reply.Images[id] = image.storageImageID
			}
			// Any new mutable component is selected by the coordinator when it
			// is actually reached, with that invocation's current environment.
			reply.ComponentPins = maps.Clone(executor.componentPins)
			reply.ComponentSources = maps.Clone(executor.componentSources)
			reply.ComponentSelections = cloneComponentSelections(executor.componentSelections)
			reply.ResolvedBases = executor.componentContinuationBases()
			delete(paused, stage.ID)
			activeCount++
			revisions[stage.ID] = reply.Revision
			event.reply <- componentControlResult{returned: reply}
		}
		capacity := parallelism - activeCount
		if componentInProcessActive(running, paused, inProcessStages) {
			capacity = 0
		}
		var ready []int
		for index, stage := range stages {
			if _, ok := pending[stage.ID]; ok && len(ready) < capacity && componentDependenciesComplete(stage, completed) {
				ready = append(ready, index)
			}
		}
		replanned := false
		progressed := false
		aliasesByStage := graphStageAliases(stages)
		for _, index := range ready {
			stage := stages[index]
			request := pending[stage.ID]
			if stage.DynamicBaseStage != "" || stage.DeferredImageSource {
				var bind planner.StageBind
				var err error
				if stage.DeferredImageSource {
					platform, parseErr := executionPlatform(stage.Platform)
					if parseErr != nil {
						return Result{}, drain(stage.ID, parseErr)
					}
					var selected ResolvedImageSource
					var resolveErr error
					if stage.SourceContext == "" {
						selected, resolveErr = executor.resolveBaseImage(graphCtx, stage.Source, platform)
					} else {
						for _, input := range plan.Contexts {
							if input.Name == stage.SourceContext {
								selected, resolveErr = executor.materializeNamedContext(graphCtx, input.Spec, platform)
								if resolveErr == nil {
									executor.resolvedBases[graphNamedContextKey(stage.SourceContext, stage.Platform)] = selected
								}
								break
							}
						}
						if selected.ImageID == "" && resolveErr == nil {
							resolveErr = fmt.Errorf("stage %s deferred context %q is unavailable", stage.ID, stage.SourceContext)
						}
					}
					if resolveErr != nil {
						return Result{}, drain(stage.ID, resolveErr)
					}
					config, configErr := imageconfig.Parse(selected.ConfigData)
					if configErr != nil {
						return Result{}, drain(stage.ID, configErr)
					}
					bind, err = stageBindFromImageConfig(config)
				} else {
					base, ok := images[stage.DynamicBaseStage]
					if !ok || base.config == nil || base.storageImageID == "" {
						return Result{}, drain(stage.ID, fmt.Errorf("stage %s dynamic base stage %s is unavailable", stage.ID, stage.DynamicBaseStage))
					}
					bind, err = stageBindFromImageConfig(base.config)
				}
				if err != nil {
					return Result{}, drain(stage.ID, err)
				}
				nextPlan, err := plan.ReplanDynamicStage(stage.ID, bind)
				if err != nil {
					return Result{}, drain(stage.ID, fmt.Errorf("stage %s dynamic base replan: %w", stage.ID, err))
				}
				nextStages, err := resolveAndValidateBuildNetwork(nextPlan.Stages, executor.options.Network, executor.options.RunControls, executor.options.Isolation)
				if err != nil {
					return Result{}, drain(stage.ID, fmt.Errorf("stage %s dynamic base replan: %w", stage.ID, err))
				}
				delta := executor.replannedBaseDelta
				if bindings != nil && bindings.replannedBaseDelta != nil {
					delta = bindings.replannedBaseDelta
				}
				if err := executor.adoptReplannedBases(graphCtx, delta); err != nil {
					return Result{}, drain(stage.ID, err)
				}
				restore, err := executor.materializePlanContexts(graphCtx, nextPlan)
				if err != nil {
					return Result{}, drain(stage.ID, err)
				}
				restores = append(restores, restore)
				protected := maps.Clone(completed)
				for stageID := range running {
					protected[stageID] = true
				}
				if err := validateReplannedStages(stages, nextStages, protected); err != nil {
					return Result{}, drain(stage.ID, err)
				}
				if bindings != nil && bindings.bindPackages != nil {
					if err := bindings.bindPackages(graphCtx, nextPlan); err != nil {
						return Result{}, drain(stage.ID, fmt.Errorf("stage %s bind replanned packages: %w", stage.ID, err))
					}
				}
				plan, stages = nextPlan, nextStages
				if err := declared.declare(graphCtx, plan, stages, bindings); err != nil {
					return Result{}, drain(stage.ID, err)
				}
				current, err := componentContinuationStage(stages, stage.ID)
				if err != nil {
					return Result{}, drain(stage.ID, err)
				}
				for _, id := range current.Dependencies {
					if completed[id] || requested[id] {
						continue
					}
					requested[id] = true
					rootCount++
					startBuild(id, request.builder)
				}
				replanned = true
				break
			}
			aliases := aliasesByStage[stage.ID]
			prepared, err := executor.prepareGraphStage(graphCtx, plan, stage, aliases, images, bindings)
			if err != nil {
				return Result{}, drain(stage.ID, err)
			}
			prepared.exports, _ = fileExportsForStage(fileExports, stage.ID, imageOutputID)
			if prepared.bound != nil {
				finished, err := executor.executeGraphStage(graphCtx, plan, prepared, aliases, images, imageOutputID, observed, true)
				if err != nil {
					return Result{}, drain(stage.ID, err)
				}
				images[stage.ID] = finished.state
				completed[stage.ID] = true
				finishedStages[stage.ID] = finished
				value, err := instructionStageResult(finished)
				request.reply <- instructionExecReply{result: value, err: err}
				delete(pending, stage.ID)
				progressed = true
				continue
			}
			eligible := 0
			for _, candidate := range stages {
				if !completed[candidate.ID] && !running[candidate.ID] && componentDependenciesComplete(candidate, completed) {
					eligible++
				}
			}
			inProcess := parallelism == 1 || runningCount == 0 && eligible == 1
			prepared.componentReturnHandler, prepared.componentSelectionHandler = componentStageCallbacks(controls, stage.ID)
			prepared.baseSelectionHandler = componentStageBaseCallback(controls, stage.ID)
			if !inProcess {
				if err := executor.prepareIsolatedStageComponents(graphCtx, &prepared); err != nil {
					return Result{}, drain(stage.ID, fmt.Errorf("stage %s component inputs: %w", stage.ID, err))
				}
			}
			delete(pending, stage.ID)
			dispatched[stage.ID] = request
			running[stage.ID] = true
			if inProcess {
				inProcessStages[stage.ID] = true
			}
			runningCount++
			activeCount++
			currentPlan := plan
			currentImages := maps.Clone(images)
			currentResolvedBases := maps.Clone(executor.resolvedBases)
			currentObserved := maps.Clone(observed)
			stageID := stage.ID
			go func() {
				executionCtx := withInstructionBuilder(graphCtx, request.builder)
				var finished executedGraphStage
				var err error
				if inProcess {
					finished, err = executor.executeGraphStage(executionCtx, currentPlan, prepared, aliases, currentImages, imageOutputID, currentObserved, true)
				} else {
					finished, err = executor.executeGraphStageIsolated(executionCtx, currentPlan, prepared, aliases, currentImages, currentResolvedBases, imageOutputID, currentObserved)
				}
				results <- stageCompletion{stageID: stageID, result: finished, err: err}
			}()
		}
		if replanned {
			continue
		}
		if progressed {
			result, done, err := reportCompleted()
			if err != nil {
				return result, drain("", err)
			}
			if done {
				return result, nil
			}
			continue
		}
		var completion stageCompletion
		select {
		case <-graphCtx.Done():
			return Result{}, drain("", graphCtx.Err())
		case request := <-declared.requests:
			if _, ok := pending[request.stageID]; ok || running[request.stageID] {
				return Result{}, drain(request.stageID, errors.New("duplicate native stage request"))
			}
			for id, state := range request.images {
				if finished := finishedStages[id]; finished.result.ManifestDigest != "" {
					// Native execution already established this stage's canonical
					// instruction ancestry, including an intentional nil barrier.
					state = finished.state
				}
				images[id] = state
				completed[id] = true
				if _, ok := finishedStages[id]; !ok {
					finishedStages[id] = executedGraphStage{state: state, root: state.root}
				}
			}
			pending[request.stageID] = request
			if len(fileExports) != 0 {
				if result, done, err := reportCompleted(); err != nil {
					return result, drain(request.stageID, err)
				} else if done {
					return result, nil
				}
			}
			continue
		case solved := <-graphResults:
			rootCount--
			if solved.err != nil {
				return Result{}, drain(solved.stageID, solved.err)
			}
			state, err := instructionStageState(solved.value)
			if err != nil {
				return Result{}, drain(solved.stageID, err)
			}
			finished := finishedStages[solved.stageID]
			if finished.result.ManifestDigest != "" {
				state = finished.state
			} else {
				state.graphEndpoint = solved.vertex
			}
			images[solved.stageID] = state
			completed[solved.stageID] = true
			finished.state, finished.root = state, state.root
			finishedStages[solved.stageID] = finished
			result, done, err := reportCompleted()
			if err != nil {
				return result, drain(solved.stageID, err)
			}
			if done {
				return result, nil
			}
			continue
		case event := <-controls:
			if !running[event.stageID] {
				event.reply <- componentControlResult{err: fmt.Errorf("control request from inactive stage %s", event.stageID)}
				continue
			}
			if event.base != nil {
				selected, err := executor.resolveInput(graphCtx, event.base.Reference, event.base.Platform, event.base.Files)
				event.reply <- componentControlResult{base: selected, err: err}
				if errors.Is(err, ErrWorkerWaitIncomplete) {
					return Result{}, drain(event.stageID, err)
				}
				continue
			}
			if event.selection != nil {
				selected, err := executor.selectCoordinatedComponent(graphCtx, *event.selection)
				event.reply <- componentControlResult{selection: selected, err: err}
				if errors.Is(err, ErrWorkerWaitIncomplete) {
					return Result{}, drain(event.stageID, err)
				}
				continue
			}
			request := event.returned
			if request == nil || request.Boundary.StageID != event.stageID || request.Revision != revisions[event.stageID] {
				return Result{}, drain(event.stageID, errors.New("invalid component continuation boundary or revision"))
			}
			if _, exists := paused[event.stageID]; exists {
				return Result{}, drain(event.stageID, errors.New("stage already paused at component return"))
			}
			nextPlan, err := plan.ReplanComponentReturn(request.Boundary, request.Environment)
			if err != nil {
				return Result{}, drain(event.stageID, err)
			}
			nextStages, err := resolveAndValidateBuildNetwork(nextPlan.Stages, executor.options.Network, executor.options.RunControls, executor.options.Isolation)
			if err != nil {
				return Result{}, drain(event.stageID, err)
			}
			protected := maps.Clone(completed)
			for id := range running {
				if id != event.stageID {
					protected[id] = true
				}
			}
			if err := validateReplannedStages(stages, nextStages, protected); err != nil {
				return Result{}, drain(event.stageID, err)
			}
			nextStage, err := componentContinuationStage(nextStages, event.stageID)
			if err != nil {
				return Result{}, drain(event.stageID, err)
			}
			previousStage, err := componentContinuationStage(stages, event.stageID)
			if err != nil {
				return Result{}, drain(event.stageID, err)
			}
			if err := validateComponentStageIdentity(previousStage, nextStage); err != nil {
				return Result{}, drain(event.stageID, err)
			}
			operations, err := componentContinuationOperations(nextPlan.Mode, nextStage, executor.options, graphStageAliases(nextStages)[nextStage.ID], images)
			if err != nil {
				return Result{}, drain(event.stageID, err)
			}
			if err := validateComponentReturnReply(*request, componentReturnReply{Operations: operations, Revision: request.Revision + 1}); err != nil {
				return Result{}, drain(event.stageID, err)
			}
			delta := executor.replannedBaseDelta
			if bindings != nil && bindings.replannedBaseDelta != nil {
				delta = bindings.replannedBaseDelta
			}
			if delta != nil {
				if err := executor.adoptReplannedBases(graphCtx, delta); err != nil {
					return Result{}, drain(event.stageID, err)
				}
			}
			restore, err := executor.materializePlanContexts(graphCtx, nextPlan)
			if err != nil {
				return Result{}, drain(event.stageID, err)
			}
			restores = append(restores, restore)
			if bindings != nil && bindings.bindPackages != nil {
				if err := bindings.bindPackages(graphCtx, nextPlan); err != nil {
					return Result{}, drain(event.stageID, err)
				}
			}
			plan, stages = nextPlan, nextStages
			if err := declared.declare(graphCtx, plan, stages, bindings); err != nil {
				return Result{}, drain(event.stageID, err)
			}
			paused[event.stageID] = event
			activeCount--
			for _, id := range nextStage.Dependencies {
				if completed[id] || requested[id] {
					continue
				}
				requested[id] = true
				rootCount++
				startBuild(id, dispatched[event.stageID].builder)
			}
			continue
		case completion = <-results:
		}
		if _, ok := paused[completion.stageID]; ok {
			delete(paused, completion.stageID)
		} else {
			activeCount--
		}
		delete(running, completion.stageID)
		runningCount--
		if completion.result.state.storageImageID != "" {
			images[completion.stageID] = completion.result.state
		}
		if completion.err != nil {
			mergeErr := mergeExports(completion.stageID, completion.result.result.Exports)
			return completion.result.result, drain(completion.stageID, errors.Join(completion.err, mergeErr))
		}
		completed[completion.stageID] = true
		finishedStages[completion.stageID] = completion.result
		if request, ok := dispatched[completion.stageID]; ok {
			value, err := instructionStageResult(completion.result)
			if value != nil {
				stage, _ := componentContinuationStage(stages, completion.stageID)
				_, rootPortable := cacheablePackageRootMetadata(completion.result.root)
				// A later checkpoint can normalize an unsupported root without
				// removing the native instruction graph's cache barrier.
				value.transient = value.transient || executor.options.StreamStdin || executor.options.Lifecycle.NoLayers || !rootPortable ||
					completion.result.state.graphEndpoint == nil && plannedFilesystemOperationCount(stage.Operations) != 0
			}
			request.reply <- instructionExecReply{result: value, err: err}
			delete(dispatched, completion.stageID)
			if err != nil {
				return Result{}, drain(completion.stageID, err)
			}
		}
		result, done, err := reportCompleted()
		if err != nil {
			return result, drain(completion.stageID, err)
		}
		if done {
			return result, nil
		}
	}
}

func graphDrainError(ctxErr error, stages []planner.Stage, primaryStage string, primary error, failures map[string]error) error {
	primaryIndex := -1
	for index, stage := range stages {
		cause := failures[stage.ID]
		if stage.ID == primaryStage && primary != nil {
			// Draining may have appended this stage's cancelled completion.
			// Rank its original failure before that shutdown noise was added.
			cause = primary
		}
		if cause != nil {
			if primaryIndex < 0 {
				primaryIndex = index
			}
			if !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
				primaryIndex = index
				break
			}
		}
	}
	if primaryIndex >= 0 {
		primaryStage = stages[primaryIndex].ID
	}
	// Keep source-order failure precedence without losing a sibling's cleanup
	// errors or incomplete-wait marker when cancellation began inside the graph.
	combined := errors.Join(ctxErr, failures[primaryStage])
	for _, stage := range stages {
		if stage.ID != primaryStage {
			combined = errors.Join(combined, failures[stage.ID])
		}
	}
	if primaryStage != "" {
		combined = errors.Join(combined, failures[""])
	}
	return combined
}

func graphStageAliases(stages []planner.Stage) map[string]map[string]string {
	ordered := stageAliases(stages)
	result := make(map[string]map[string]string, len(stages))
	for index, stage := range stages {
		result[stage.ID] = ordered[index]
	}
	return result
}

func validateReplannedStages(previous, next []planner.Stage, completed map[string]bool) error {
	previousByID := make(map[string]planner.Stage, len(previous))
	for _, stage := range previous {
		previousByID[stage.ID] = stage
	}
	nextByID := make(map[string]planner.Stage, len(next))
	for _, stage := range next {
		nextByID[stage.ID] = stage
	}
	for stageID := range completed {
		nextStage, retained := nextByID[stageID]
		if !retained {
			return fmt.Errorf("dynamic replan removed completed stage %s", stageID)
		}
		if !reflect.DeepEqual(previousByID[stageID], nextStage) {
			return fmt.Errorf("dynamic replan changed completed stage %s", stageID)
		}
	}
	return nil
}

func (executor *graphExecutor) adoptReplannedBases(ctx context.Context, takeDelta func() map[ResolvedBaseKey]ResolvedImageSource) error {
	if takeDelta == nil {
		return errors.New("dynamic replan produced no explicit selected-base delta")
	}
	for key, selected := range takeDelta() {
		if existing, found := executor.resolvedBases[key]; found {
			if existing.ImageID != selected.ImageID || existing.Artifact != selected.Artifact || existing.Selected.Digest != selected.Selected.Digest || !bytes.Equal(existing.ConfigData, selected.ConfigData) {
				return fmt.Errorf("replanned base %q changed immutable selection", key.Reference)
			}
			continue
		}
		platform, err := executionPlatform(key.Platform)
		if err != nil {
			return fmt.Errorf("replanned base %q platform: %w", key.Reference, err)
		}
		resolver := executor.options.Resolver
		if strings.HasPrefix(key.Reference, graphNamedContextPrefix) {
			resolver = nil
		}
		materialized, err := materializeImageSource(ctx, resolver, key.Reference, platform, executor.store, platformSystemContext(executor.system, platform), selected)
		if err != nil {
			return fmt.Errorf("materialize replanned base %q: %w", key.Reference, err)
		}
		executor.resolvedBases[key] = materialized
	}
	return nil
}

func (executor *graphExecutor) stageProgressPrefix(stage planner.Stage, bindings *graphBindings) string {
	prefix, total := executor.options.ProgressPrefix, executor.options.progressStageTotal
	if bindings != nil {
		prefix, total = bindings.progressPrefix, bindings.progressStageTotal
	}
	return graphProgressPrefix(stage, prefix, total)
}

func (executor *graphExecutor) prepareGraphStage(ctx context.Context, plan *planner.Plan, stage planner.Stage, aliases map[string]string, images map[string]stageState, bindings *graphBindings) (preparedGraphStage, error) {
	if err := executor.materializeStageInputs(ctx, plan, stage, aliases); err != nil {
		return preparedGraphStage{}, err
	}
	prepared := preparedGraphStage{stage: stage, base: "scratch", logical: imageconfig.New(), progressPrefix: executor.stageProgressPrefix(stage, bindings)}
	if bindings != nil {
		prepared.delivery = bindings.delivery
	}
	// Snapshot invocation ancestry before the worker goroutine can race a sibling selection.
	prepared.activeComponents = maps.Clone(executor.activeComponents)
	prepared.activeLocalComponents = maps.Clone(executor.activeLocalComponents)
	if stage.Kind == "package-input" {
		if bindings == nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s package input has no component binding", stage.ID)
		}
		bound, ok := bindings.packages[stage.ID]
		if !ok || bound.storageImageID == "" || bound.config == nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s package input is unavailable", stage.ID)
		}
		prepared.bound = &bound
		return prepared, nil
	}
	if stage.Kind == "extend" {
		if bindings == nil || bindings.caller.storageImageID == "" || bindings.caller.config == nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s extend caller is unavailable", stage.ID)
		}
		prepared.preserveBaseImageAnnotations = true
		prepared.graphEndpoint = bindings.caller.graphEndpoint
		prepared.base = bindings.caller.storageImageID
		prepared.baseManifest = bindings.caller.manifestDigest
		prepared.baseRoot = bindings.caller.root
		prepared.retainsCaller = true
		prepared.logical = bindings.caller.config.Continue()
	} else if stage.SourceContext != "" {
		resolved, ok := executor.namedContext(stage.SourceContext, stage.Platform)
		if !ok {
			return preparedGraphStage{}, fmt.Errorf("stage %s named context %q was not materialized", stage.ID, stage.SourceContext)
		}
		if err := validateSelectedInput(resolved, false); err != nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s: %w", stage.ID, err)
		}
		prepared.base = resolved.ImageID
		prepared.baseManifest = resolved.Selected.Digest
		var err error
		for _, input := range plan.Contexts {
			if input.Name == stage.SourceContext && input.Kind == buildcontext.DockerImage {
				prepared.baseName, err = sourceBaseName(executor.store, resolved)
				if err != nil {
					return preparedGraphStage{}, fmt.Errorf("stage %s base name: %w", stage.ID, err)
				}
				break
			}
		}
		prepared.logical, err = imageconfig.Parse(resolved.ConfigData)
		if err != nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s named context config: %w", stage.ID, err)
		}
	} else if baseStageID := aliases[strings.ToLower(stage.Source)]; baseStageID != "" {
		previous := images[baseStageID]
		if previous.storageImageID == "" || previous.config == nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s depends on unavailable stage %s", stage.ID, baseStageID)
		}
		prepared.preserveBaseImageAnnotations = true
		prepared.graphEndpoint = previous.graphEndpoint
		prepared.base = previous.storageImageID
		prepared.baseManifest = previous.manifestDigest
		prepared.baseRoot = previous.root
		prepared.retainsCaller = previous.retainsCaller
		prepared.logical = previous.config.Clone()
	} else if stage.Source != "" && !strings.EqualFold(stage.Source, "scratch") {
		key := ResolvedBaseKey{Reference: stage.Source, Platform: stage.Platform}
		resolved, ok := executor.resolvedBases[key]
		if !ok {
			if plan.Mode == planner.Invoke {
				return preparedGraphStage{}, fmt.Errorf("stage %s invocation base %q was not selected during planning", stage.ID, stage.Source)
			}
			platform, parseErr := platforms.Parse(stage.Platform)
			if parseErr != nil {
				return preparedGraphStage{}, fmt.Errorf("stage %s platform: %w", stage.ID, parseErr)
			}
			var err error
			resolved, err = executor.resolveBaseImage(ctx, stage.Source, platform)
			if err != nil {
				return preparedGraphStage{}, fmt.Errorf("stage %s: %w", stage.ID, err)
			}
		}
		if err := validateSelectedInput(resolved, false); err != nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s: %w", stage.ID, err)
		}
		prepared.base = resolved.ImageID
		prepared.baseManifest = resolved.Selected.Digest
		var err error
		prepared.baseName, err = sourceBaseName(executor.store, resolved)
		if err != nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s base name: %w", stage.ID, err)
		}
		prepared.logical, err = imageconfig.Parse(resolved.ConfigData)
		if err != nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s base config: %w", stage.ID, err)
		}
	}
	prepared.baseLogical = prepared.logical.Continue()
	if stage.Kind == "from" || stage.Kind == "package" {
		if err := seedStagePath(prepared.logical); err != nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s default environment: %w", stage.ID, err)
		}
	}
	if plan.Mode == planner.Build {
		if err := prepared.logical.PrepareStage(executor.options.ImageControls); err != nil {
			return preparedGraphStage{}, fmt.Errorf("stage %s apply image controls: %w", stage.ID, err)
		}
	}
	mergedOperations, historyErr := mergeHistoryOperations(normalizeGraphOperationContexts(plan.Mode, stage.Operations), stage.History)
	if historyErr != nil {
		return preparedGraphStage{}, fmt.Errorf("stage %s history: %w", stage.ID, historyErr)
	}
	prepared.operations = mergedOperations
	for operationIndex, operation := range prepared.operations {
		for _, reference := range operationStageReferences(operation) {
			if reference.context != "" {
				if _, ok := executor.namedContext(reference.context, stage.Platform); !ok {
					return preparedGraphStage{}, fmt.Errorf("stage %s operation %d named context %q was not materialized", stage.ID, operationIndex+1, reference.context)
				}
				continue
			}
			from := reference.source
			if aliases[strings.ToLower(from)] != "" {
				continue
			}
			key := ResolvedBaseKey{Reference: from, Platform: stage.Platform}
			files := operation.Name == "copy" || operation.Name == "add" || operation.Name == "run"
			if selected, found := executor.resolvedBases[key]; found {
				if err := validateSelectedInput(selected, files); err != nil {
					return preparedGraphStage{}, fmt.Errorf("stage %s operation %d: %w", stage.ID, operationIndex+1, err)
				}
				continue
			}
			if plan.Mode == planner.Invoke {
				return preparedGraphStage{}, fmt.Errorf("stage %s operation %d image source %q was not selected during planning", stage.ID, operationIndex+1, from)
			}
			platform, parseErr := platforms.Parse(stage.Platform)
			if parseErr != nil {
				return preparedGraphStage{}, fmt.Errorf("stage %s operation %d platform: %w", stage.ID, operationIndex+1, parseErr)
			}
			if _, err := executor.resolveInput(ctx, from, platform, files); err != nil {
				return preparedGraphStage{}, fmt.Errorf("stage %s operation %d image source %q: %w", stage.ID, operationIndex+1, from, err)
			}
		}
	}
	if stage.Kind == "from" {
		if stage.InheritedOnBuildPlanned {
			if err := prepared.logical.ClearOnBuild(); err != nil {
				return preparedGraphStage{}, fmt.Errorf("stage %s clear planned ONBUILD: %w", stage.ID, err)
			}
		} else {
			inherited, err := consumeOnBuild(prepared.logical)
			if err != nil {
				return preparedGraphStage{}, fmt.Errorf("stage %s inherited ONBUILD: %w", stage.ID, err)
			}
			if len(inherited) != 0 {
				prepared.operations = append(inherited, prepared.operations...)
			}
		}
	}
	resolvedOperations, err := resolveAndValidateBuildNetwork([]planner.Stage{{ID: stage.ID, Operations: prepared.operations}}, executor.options.Network, executor.options.RunControls, executor.options.Isolation)
	if err != nil {
		return preparedGraphStage{}, err
	}
	prepared.operations = resolvedOperations[0].Operations
	if bindings != nil {
		scope := bindings.cacheScope
		scope.Stage = stage.ID
		prepared.cacheScope = &scope
		prepared.cacheMountID, err = scopedCacheMountIDResolver(scope)
	} else {
		scope, scopeErr := graphCacheMountScope(plan, stage)
		if scopeErr != nil {
			err = scopeErr
		} else {
			prepared.cacheScope = &scope
			prepared.cacheMountID, err = scopedCacheMountIDResolver(scope)
		}
	}
	if err != nil {
		return preparedGraphStage{}, fmt.Errorf("stage %s cache mount scope: %w", stage.ID, err)
	}
	if bindings == nil && executor.options.CacheMountID != nil {
		prepared.cacheScope = nil
		prepared.cacheMountID = executor.options.CacheMountID
	}
	return prepared, nil
}

// Planning pins image metadata; only a demanded native stage needs its files.
// Keep this boundary shared by declared graph operations and component replans.
func (executor *graphExecutor) materializeStageInputs(ctx context.Context, plan *planner.Plan, stage planner.Stage, aliases map[string]string) error {
	var keys []ResolvedBaseKey
	if stage.SourceContext != "" {
		keys = append(keys, graphNamedContextKey(stage.SourceContext, stage.Platform))
	} else if stage.Kind != "package-input" && stage.Kind != "extend" && aliases[strings.ToLower(stage.Source)] == "" {
		keys = append(keys, ResolvedBaseKey{Reference: stage.Source, Platform: stage.Platform})
	}
	for _, operation := range stage.Operations {
		for _, reference := range operationStageReferences(operation) {
			if aliases[strings.ToLower(reference.source)] != "" {
				continue
			}
			key := ResolvedBaseKey{Reference: reference.source, Platform: stage.Platform}
			if reference.context != "" {
				key = graphNamedContextKey(reference.context, stage.Platform)
			}
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		selected, found := executor.resolvedBases[key]
		if !found && plan.Mode != planner.Invoke && key.Reference != "" && !strings.EqualFold(key.Reference, "scratch") && aliases[strings.ToLower(key.Reference)] == "" && !strings.HasPrefix(key.Reference, graphNamedContextPrefix) {
			platform, err := executionPlatform(key.Platform)
			if err != nil {
				return err
			}
			selected, err = executor.resolveInput(ctx, key.Reference, platform, key.Reference != stage.Source)
			if err != nil {
				return err
			}
			found = true
		}
		if !found || !selected.Remote {
			continue
		}
		platform, err := executionPlatform(key.Platform)
		if err != nil {
			return err
		}
		value, err := materializeImageSource(ctx, executor.options.Resolver, selected.Reference, platform, executor.store, platformSystemContext(executor.system, platform), selected)
		if err != nil {
			return fmt.Errorf("stage %s materialize input %q: %w", stage.ID, key.Reference, err)
		}
		executor.resolvedBases[key] = value
	}
	return nil
}

// resolveBaseImage shares the immutable per-build image selection between
// invocation planning and graph execution.
func (executor *graphExecutor) resolveBaseImage(ctx context.Context, reference string, platform v1.Platform) (ResolvedImageSource, error) {
	return executor.resolveInput(ctx, reference, platform, false)
}

func (executor *graphExecutor) resolveFileInput(ctx context.Context, reference string, platform v1.Platform) (ResolvedImageSource, error) {
	return executor.resolveInput(ctx, reference, platform, true)
}

func (executor *graphExecutor) resolveInput(ctx context.Context, reference string, platform v1.Platform, files bool) (ResolvedImageSource, error) {
	platformString, err := componentPlatformString(platform)
	if err != nil {
		return ResolvedImageSource{}, err
	}
	key := ResolvedBaseKey{Reference: reference, Platform: platformString}
	if resolved, found := executor.resolvedBases[key]; found {
		if err := validateSelectedInput(resolved, files); err != nil {
			return ResolvedImageSource{}, err
		}
		return resolved, nil
	}
	var resolved ResolvedImageSource
	deferred, err := deferredPolicySource(executor.sourcePolicy)(reference)
	if err != nil {
		return ResolvedImageSource{}, err
	}
	if executor.baseSelectionHandler != nil && !deferred {
		resolved, err = executor.baseSelectionHandler(ctx, baseSelectionRequest{Reference: reference, Platform: platform, Files: files})
	} else if parent := executor.options.componentParent; parent != nil && !deferred {
		resolved, err = parent.resolveInput(ctx, reference, platform, files)
	} else if files && executor.options.Resolver != nil && executor.options.Resolver.PullPolicy() != oci.PullNewer {
		resolved, err = selectFileSourceWithPolicy(ctx, executor.options.Resolver, reference, platform, executor.store, platformSystemContext(executor.system, platform), executor.options.ContextDir, executor.sourcePolicy)
	} else if files {
		resolved, err = resolveFileSourceWithPolicy(ctx, executor.options.Resolver, reference, platform, executor.store, platformSystemContext(executor.system, platform), executor.options.ContextDir, executor.sourcePolicy)
	} else {
		resolved, err = selectBaseSourceWithPolicy(ctx, executor.options.Resolver, reference, platform, executor.store, platformSystemContext(executor.system, platform), executor.options.ContextDir, executor.sourcePolicy)
	}
	if err != nil {
		return ResolvedImageSource{}, err
	}
	if err := validateSelectedInput(resolved, files); err != nil {
		return ResolvedImageSource{}, err
	}
	if executor.resolvedBases == nil {
		executor.resolvedBases = make(map[ResolvedBaseKey]ResolvedImageSource)
	}
	executor.resolvedBases[key] = resolved
	return resolved, nil
}

func (executor *graphExecutor) executeGraphStage(ctx context.Context, plan *planner.Plan, prepared preparedGraphStage, aliases map[string]string, images map[string]stageState, imageOutputID string, observed map[string]bool, allowInstructionCache bool) (executedGraphStage, error) {
	stage := prepared.stage
	prepared.operations = graphStageLabelOperations(prepared.operations, stage, executor.options.Lifecycle.StageLabels, aliases, images)

	if prepared.bound != nil {
		return executedGraphStage{state: *prepared.bound}, nil
	}
	progress := stageProgress{writer: executor.progress, prefix: prepared.progressPrefix, total: len(prepared.operations) + 1}
	instruction := definition.Instruction{Name: stage.Kind}
	if stage.Kind == "from" {
		instruction.Arguments = []string{stage.Source}
	}
	if stage.Name != "" {
		instruction.Arguments = append(instruction.Arguments, "AS", stage.Name)
	}
	progress.step(1, instruction)
	builderOptions, err := newBuilderOptionsWithHosts(prepared.base, executor.isolation, executor.capabilities, executor.network, os.TempDir(), executor.options.Output.Format, executor.options.AddHosts, executor.options.RunControls)
	if err != nil {
		return executedGraphStage{}, fmt.Errorf("stage %s output format: %w", stage.ID, err)
	}
	stagePlatform, err := executionPlatform(stage.Platform)
	if err != nil {
		return executedGraphStage{}, fmt.Errorf("stage %s platform: %w", stage.ID, err)
	}
	builderOptions.SystemContext = platformSystemContext(executor.system, stagePlatform)
	builderOptions.Container = executor.builderContainerName(stage.ID)
	builderBase := prepared.base
	if prepared.baseManifest != "" {
		builderBase, err = oci.SelectedStoredImage(ctx, executor.store, prepared.base, prepared.baseManifest)
		if err != nil {
			return executedGraphStage{}, fmt.Errorf("stage %s select base manifest %s: %w", stage.ID, prepared.baseManifest, err)
		}
	}
	selectedBuilderOptions := builderOptions
	selectedBuilderOptions.FromImage = builderBase
	selectedBuilderOptions.PreserveBaseImageAnns = prepared.preserveBaseImageAnnotations
	builder, err := upstream.NewBuilder(ctx, executor.store, selectedBuilderOptions)
	if err != nil {
		return executedGraphStage{}, fmt.Errorf("create Buildah builder for stage %s from %q: %w", stage.ID, prepared.base, err)
	}
	if !prepared.preserveBaseImageAnnotations && prepared.baseName != "" {
		builder.SetAnnotation(v1.AnnotationBaseImageName, prepared.baseName)
	}
	if prepared.baseManifest != "" {
		builder.FromImage = prepared.base
		builder.FromImageID = prepared.base
	}
	builder.SetOS(stagePlatform.OS)
	builder.SetArchitecture(stagePlatform.Architecture)
	builder.SetVariant(stagePlatform.Variant)
	if prepared.baseRoot != nil {
		if err := restorePackageRootMetadata(executor.store, builder, prepared.baseRoot); err != nil {
			_ = builder.Delete()
			return executedGraphStage{}, err
		}
	}
	rootBaseline, err := capturePackageRootMetadata(executor.store, builder)
	if err != nil {
		_ = builder.Delete()
		return executedGraphStage{}, fmt.Errorf("stage %s root metadata baseline: %w", stage.ID, err)
	}
	var effectiveBase string
	retainsCaller := prepared.retainsCaller
	var graphEndpoint *instructionVertex
	imageID, stageResult, rootMetadata, err := executor.executePlanStage(ctx, builder, builderOptions, prepared.operations, aliases, images, stagePlatform, prepared.cacheMountID, prepared.logical, prepared.baseLogical, prepared.baseManifest, rootBaseline, stage.ID == imageOutputID, graphStageNeedsRootMetadata(plan, stage.ID, observed), allowInstructionCache, progress, &effectiveBase, &retainsCaller, prepared.componentReturnHandler, prepared.graphEndpoint, &graphEndpoint, prepared.exports, prepared.delivery)
	if err != nil {
		return executedGraphStage{result: stageResult}, fmt.Errorf("stage %s: %w", stage.ID, err)
	}
	if stage.ID == imageOutputID {
		progress.commit(executor.options.ProgressReference)
	}
	progress.image(imageID)
	manifestDigest := digest.Digest(stageResult.ManifestDigest)
	return executedGraphStage{state: stageState{graphEndpoint: graphEndpoint, storageImageID: imageID, manifestDigest: manifestDigest, config: prepared.logical, root: rootMetadata, baseImageID: effectiveBase, retainsCaller: retainsCaller}, result: stageResult, root: rootMetadata}, nil
}

func normalizeGraphOperationContexts(mode planner.Mode, operations []planner.Operation) []planner.Operation {
	want := ""
	switch mode {
	case planner.Publish:
		want = "publisher"
	case planner.Invoke:
		want = "caller"
	}
	if want == "" {
		return operations
	}
	result := slices.Clone(operations)
	for index := range result {
		if result[index].InputContext == want {
			result[index].InputContext = "build"
		}
		if len(result[index].MountContexts) != 0 {
			result[index].MountContexts = maps.Clone(result[index].MountContexts)
			for child, contextName := range result[index].MountContexts {
				if contextName == want {
					result[index].MountContexts[child] = "build"
				}
			}
		}
	}
	return result
}

func mergeHistoryOperations(operations []planner.Operation, history []planner.HistoryOperation) ([]planner.Operation, error) {
	if len(history) == 0 {
		return operations, nil
	}
	previous := 0
	for index, entry := range history {
		if entry.Before < previous || entry.Before > len(operations) {
			return nil, fmt.Errorf("entry %d has invalid position %d", index+1, entry.Before)
		}
		if entry.Operation.Name != "arg" {
			return nil, fmt.Errorf("entry %d contains executable instruction %q", index+1, entry.Operation.Name)
		}
		if err := definition.ValidateResolved(entry.Operation.Instruction); err != nil {
			return nil, fmt.Errorf("entry %d: %w", index+1, err)
		}
		previous = entry.Before
	}
	result := make([]planner.Operation, 0, len(operations)+len(history))
	historyIndex := 0
	for operationIndex := 0; operationIndex <= len(operations); operationIndex++ {
		for historyIndex < len(history) && history[historyIndex].Before == operationIndex {
			result = append(result, history[historyIndex].Operation)
			historyIndex++
		}
		if operationIndex < len(operations) {
			result = append(result, operations[operationIndex])
		}
	}
	return result, nil
}

type stageReference struct {
	source  string
	name    string
	context string
}

func operationStageReferences(operation planner.Operation) []stageReference {
	references := []stageReference{}
	if (operation.Name == "copy" || operation.Name == "add") && operation.Properties["from"] != "" {
		references = append(references, stageReference{source: operation.Properties["from"], name: strings.ToUpper(operation.Name) + " --from", context: operation.InputContext})
	}
	for mountIndex, mount := range operation.Children {
		if mount.Properties["from"] != "" {
			references = append(references, stageReference{source: mount.Properties["from"], name: fmt.Sprintf("RUN mount %d from", mountIndex+1), context: operation.MountContexts[mountIndex]})
		}
	}
	return references
}

func validateStandaloneGraph(plan *planner.Plan) ([]planner.Stage, string, error) {
	if plan == nil {
		return nil, "", errors.New("plan is nil")
	}
	if plan.Mode != planner.Build || plan.DefinitionType != "container" {
		return nil, "", errors.New("direct Buildah graph requires a standalone container build plan")
	}
	if len(plan.Outputs) != 1 {
		return nil, "", fmt.Errorf("direct Buildah graph requires exactly one output, got %d", len(plan.Outputs))
	}
	if len(plan.Stages) == 0 {
		return nil, "", errors.New("direct Buildah graph requires at least one stage")
	}
	externalInputs := make(map[string]bool, len(plan.Inputs))
	namedContexts := make(map[string]bool, len(plan.Contexts))
	for _, input := range plan.Contexts {
		name := strings.ToLower(input.Name)
		if name == "" || namedContexts[name] {
			return nil, "", fmt.Errorf("plan contains invalid or duplicate named context %q", input.Name)
		}
		namedContexts[name] = true
	}
	for _, input := range plan.Inputs {
		switch input.Kind {
		case "image":
			externalInputs[input.Reference] = true
		case "context":
			if !namedContexts[strings.ToLower(input.Reference)] {
				return nil, "", fmt.Errorf("plan context input %q has no materialization specification", input.Reference)
			}
		case "component":
			// Component references are resolved at their source-ordered operation.
		default:
			return nil, "", fmt.Errorf("plan input kind %q is not supported", input.Kind)
		}
	}
	if _, err := executionPlatform(plan.Platform); err != nil {
		return nil, "", fmt.Errorf("build platform: %w", err)
	}

	knownIDs := make(map[string]bool, len(plan.Stages))
	stagePlatforms := make(map[string]string, len(plan.Stages))
	aliases := make(map[string]string, len(plan.Stages))
	for _, stage := range plan.Stages {
		if stage.Kind != "from" {
			return nil, "", fmt.Errorf("stage %s kind %q is not supported", stage.ID, stage.Kind)
		}
		if _, err := executionPlatform(stage.Platform); err != nil {
			return nil, "", fmt.Errorf("stage %s platform: %w", stage.ID, err)
		}
		if knownIDs[stage.ID] {
			return nil, "", fmt.Errorf("duplicate stage ID %q", stage.ID)
		}
		baseID := ""
		if stage.SourceContext != "" {
			if !namedContexts[strings.ToLower(stage.SourceContext)] {
				return nil, "", fmt.Errorf("stage %s named context %q is unavailable", stage.ID, stage.SourceContext)
			}
		} else if !strings.EqualFold(stage.Source, "scratch") {
			baseID = aliases[strings.ToLower(stage.Source)]
			if baseID == "" && !externalInputs[stage.Source] {
				return nil, "", fmt.Errorf("stage %s external base %q lacks a declared image input", stage.ID, stage.Source)
			}
			if baseID != "" && stagePlatforms[baseID] != stage.Platform {
				return nil, "", fmt.Errorf("stage %s platform %q differs from base stage %s platform %q", stage.ID, stage.Platform, baseID, stagePlatforms[baseID])
			}
		}
		wantDependencies := []string{}
		if baseID != "" {
			wantDependencies = append(wantDependencies, baseID)
		}
		if stage.AfterStage != "" {
			if aliases[stage.AfterStage] == "" {
				return nil, "", fmt.Errorf("stage %s after dependency %q is unavailable", stage.ID, stage.AfterStage)
			}
			if !slices.Contains(wantDependencies, stage.AfterStage) {
				wantDependencies = append(wantDependencies, stage.AfterStage)
			}
		}
		for operationIndex, operation := range stage.Operations {
			for _, reference := range operationStageReferences(operation) {
				if reference.context != "" {
					if !namedContexts[strings.ToLower(reference.context)] {
						return nil, "", fmt.Errorf("stage %s operation %d: %s references unavailable named context %q", stage.ID, operationIndex+1, reference.name, reference.context)
					}
					continue
				}
				sourceID := aliases[strings.ToLower(reference.source)]
				if sourceID == "" {
					if externalInputs[reference.source] {
						continue
					}
					return nil, "", fmt.Errorf("stage %s operation %d: %s references an unavailable stage %q", stage.ID, operationIndex+1, reference.name, reference.source)
				}
				if !slices.Contains(wantDependencies, sourceID) {
					wantDependencies = append(wantDependencies, sourceID)
				}
			}
		}
		if len(stage.Dependencies) != len(wantDependencies) {
			return nil, "", fmt.Errorf("stage %s dependencies %v do not match source dependencies %v", stage.ID, stage.Dependencies, wantDependencies)
		}
		for _, dependency := range stage.Dependencies {
			if !slices.Contains(wantDependencies, dependency) {
				return nil, "", fmt.Errorf("stage %s dependency %q is not a source dependency", stage.ID, dependency)
			}
		}
		knownIDs[stage.ID] = true
		stagePlatforms[stage.ID] = stage.Platform
		aliases[stage.ID] = stage.ID
		if stage.Name != "" {
			aliases[strings.ToLower(stage.Name)] = stage.ID
		}
	}
	outputID := plan.Outputs[0]
	if !knownIDs[outputID] {
		return nil, "", fmt.Errorf("output %q does not identify an executed stage", outputID)
	}
	if stagePlatforms[outputID] != plan.Platform {
		return nil, "", fmt.Errorf("output stage %s platform %q differs from plan platform %q", outputID, stagePlatforms[outputID], plan.Platform)
	}
	if plan.Stages[len(plan.Stages)-1].ID != outputID {
		return nil, "", fmt.Errorf("selected output must be the final stage in its retained graph")
	}
	return slices.Clone(plan.Stages), outputID, nil
}

func lowerGraphOperationsWithSelectedImages(planned []planner.Operation, aliases map[string]string, images map[string]stageState, store storage.Store, shell []string, cacheMountID CacheMountIDResolver, selectedBases map[ResolvedBaseKey]ResolvedImageSource) ([]Operation, error) {
	result := make([]Operation, 0, len(planned))
	for index, operation := range planned {
		if operation.Name == "component" {
			result = append(result, componentGraphOperation{planned: operation})
			continue
		}
		from := operation.Properties["from"]
		if (operation.Name == "copy" || operation.Name == "add") && from != "" {
			stageID := aliases[strings.ToLower(from)]
			imageID := ""
			var artifact *ResolvedImageSource
			if operation.InputContext != "" {
				imageID = selectedNamedContextImage(selectedBases, operation.InputContext)
				if imageID == "" {
					return nil, fmt.Errorf("operation %d %s: named context %q is unavailable", index+1, operation.Name, operation.InputContext)
				}
			}
			if imageID == "" {
				if stageID != "" {
					imageID = images[stageID].storageImageID
				} else {
					for key, selected := range selectedBases {
						if key.Reference == from {
							if err := validateSelectedInput(selected, true); err != nil {
								return nil, fmt.Errorf("operation %d %s: %w", index+1, operation.Name, err)
							}
							if imageID != "" && (selected.Artifact || imageID != selected.ImageID) || artifact != nil && (!selected.Artifact || artifact.Selected.Digest != selected.Selected.Digest) {
								return nil, fmt.Errorf("operation %d %s: source %q has multiple selected platforms", index+1, operation.Name, from)
							}
							if selected.Artifact {
								copy := selected
								artifact = &copy
							} else {
								imageID = selected.ImageID
							}
						}
					}
				}
			}
			if imageID == "" && artifact == nil {
				return nil, fmt.Errorf("operation %d %s: source stage or selected image %q is unavailable", index+1, operation.Name, from)
			}
			instruction := operation.Instruction
			instruction.Properties = maps.Clone(instruction.Properties)
			delete(instruction.Properties, "from")
			lowered, _, err := lowerCopyOrAdd(instruction, "build")
			if err != nil {
				return nil, fmt.Errorf("operation %d %s: %w", index+1, operation.Name, err)
			}
			switch copied := lowered[0].(type) {
			case Copy:
				result = append(result, copyFromImageOperation{
					store: store, imageID: imageID, artifact: artifact, sources: copied.Sources, destination: copied.Destination,
					inlineFiles: copied.InlineFiles,
					options:     upstream.AddAndCopyOptions{Chown: copied.Chown, Chmod: copied.Chmod, Parents: copied.Parents, Excludes: copied.Excludes, Link: copied.Link},
				})
			case Add:
				extract := copied.Unpack == nil || *copied.Unpack
				result = append(result, copyFromImageOperation{
					store: store, imageID: imageID, artifact: artifact, sources: copied.Sources, destination: copied.Destination,
					inlineFiles: copied.InlineFiles,
					extract:     extract, options: upstream.AddAndCopyOptions{Chown: copied.Chown, Chmod: copied.Chmod, Checksum: copied.Checksum, Parents: copied.Parents, Excludes: copied.Excludes, Link: copied.Link},
				})
			default:
				return nil, fmt.Errorf("operation %d %s: unexpected lowering type %T", index+1, operation.Name, lowered[0])
			}
			continue
		}
		var boundMountSources map[int]string
		var artifactMountSources map[int]ResolvedImageSource
		if operation.Name == "run" {
			for mountIndex, mount := range operation.Children {
				from := mount.Properties["from"]
				if from == "" {
					continue
				}
				stageID := aliases[strings.ToLower(from)]
				imageID := ""
				if contextName := operation.MountContexts[mountIndex]; contextName != "" {
					imageID = selectedNamedContextImage(selectedBases, contextName)
					if imageID == "" {
						return nil, fmt.Errorf("operation %d RUN mount %d: named context %q is unavailable", index+1, mountIndex+1, contextName)
					}
				}
				if imageID == "" {
					if stageID != "" {
						imageID = images[stageID].storageImageID
					} else {
						for key, selected := range selectedBases {
							if key.Reference == from {
								if err := validateSelectedInput(selected, true); err != nil {
									return nil, err
								}
								selectedID := selected.ImageID
								if selected.Artifact {
									if len(mount.Arguments) != 1 || mount.Arguments[0] != "bind" {
										return nil, fmt.Errorf("artifact RUN source requires a bind mount")
									}
									properties, err := normalizeRunMountProperties("bind", mount.Properties)
									if err != nil {
										return nil, err
									}
									if value := properties["readonly"]; value != "" {
										readonly, err := strconv.ParseBool(value)
										if err != nil || !readonly {
											return nil, fmt.Errorf("artifact RUN mounts are read-only")
										}
									}
									selectedID = selected.Selected.Digest.Encoded()
									if artifactMountSources == nil {
										artifactMountSources = map[int]ResolvedImageSource{}
									}
									artifactMountSources[mountIndex] = selected
								}
								if imageID != "" && imageID != selectedID {
									return nil, fmt.Errorf("operation %d RUN mount %d: source %q has multiple selected platforms", index+1, mountIndex+1, from)
								}
								imageID = selectedID
							}
						}
					}
				}
				if imageID == "" {
					return nil, fmt.Errorf("operation %d RUN mount %d: source stage or selected image %q is unavailable", index+1, mountIndex+1, from)
				}
				if boundMountSources == nil {
					boundMountSources = make(map[int]string)
				}
				boundMountSources[mountIndex] = imageID
			}
		}
		lowered, nextShell, err := lowerOperationWithCacheMountIDs(operation, shell, cacheMountID, boundMountSources)
		if err != nil {
			return nil, fmt.Errorf("operation %d %q: %w", index+1, operation.Name, err)
		}
		if len(boundMountSources) != 0 {
			for loweredIndex, item := range lowered {
				if run, ok := item.(Run); ok {
					run.sourceStore = store
					compact := 0
					for child, mount := range operation.Children {
						if mount.Name != "mount" {
							continue
						}
						if selected, ok := artifactMountSources[child]; ok {
							copy := selected
							run.Mounts[compact].Artifact = &copy
						}
						compact++
					}
					lowered[loweredIndex] = run
				}
			}
		}
		result = append(result, lowered...)
		if nextShell != nil {
			shell = nextShell
		}
	}
	return result, nil
}

func selectedNamedContextImage(selected map[ResolvedBaseKey]ResolvedImageSource, name string) string {
	reference := graphNamedContextPrefix + strings.ToLower(name)
	imageID := ""
	for key, source := range selected {
		if key.Reference != reference || source.ImageID == "" {
			continue
		}
		if imageID != "" && imageID != source.ImageID {
			return ""
		}
		imageID = source.ImageID
	}
	return imageID
}

// componentGraphOperation preserves a component call's position among lowered
// operations. graphExecutor intercepts it before the generic operation path.
type componentGraphOperation struct {
	planned planner.Operation
}

func (componentGraphOperation) apply(operationBuilder, string) error {
	return errors.New("component operation was not intercepted by graph executor")
}

type historyOnlyOperation struct{}

func (historyOnlyOperation) apply(operationBuilder, string) error { return nil }

type copyFromImageOperation struct {
	store       storage.Store
	imageID     string
	artifact    *ResolvedImageSource
	sources     []string
	inlineFiles []definition.InlineFile
	destination string
	extract     bool
	options     upstream.AddAndCopyOptions
}

func (operation copyFromImageOperation) apply(builder operationBuilder, _ string) error {
	native, ok := builder.(nativeBuilder)
	if !ok {
		return errors.New("COPY --from requires a native Buildah builder")
	}
	if err := addInlineData(builder, operation.destination, operation.inlineFiles, inlineCopyOptions(operation.options)); err != nil {
		return err
	}
	if len(operation.sources) != 0 {
		if err := operation.copyFiles(context.Background(), native.Builder, operation.options); err != nil {
			return err
		}
	}
	return nil
}

func linkedCopyOrAdd(operation Operation) bool {
	switch value := operation.(type) {
	case Copy:
		return value.Link
	case Add:
		return value.Link
	case copyFromImageOperation:
		return value.options.Link
	default:
		return false
	}
}

func (executor *graphExecutor) executePlanStage(ctx context.Context, builder *upstream.Builder, builderOptions upstream.BuilderOptions, planned []planner.Operation, aliases map[string]string, images map[string]stageState, platform v1.Platform, cacheMountID CacheMountIDResolver, logical, baseLogical *imageconfig.Config, baseManifest digest.Digest, rootBaseline *PackageRootMetadata, output, captureRoot, allowInstructionCache bool, progress stageProgress, effectiveBase *string, retainsCaller *bool, returnEnvironment componentReturnHandler, graphParent *instructionVertex, graphOutput **instructionVertex, fileExports []api.FileExport, deliveries ...*oci.ComponentDelivery) (imageID string, result Result, root *PackageRootMetadata, retErr error) {
	var delivery *oci.ComponentDelivery
	if len(deliveries) != 0 {
		delivery = deliveries[0]
	}
	if returnEnvironment == nil {
		returnEnvironment = executor.componentReturnHandler
	}
	store := executor.store
	options := executor.options
	current := builder
	currentManifest := baseManifest
	graphEndpoint := graphParent
	graphBarrier := false
	var activeSolve *instructionSolve
	defer func() {
		if activeSolve != nil {
			activeSolve.abort()
		}
		if graphOutput != nil {
			*graphOutput = graphEndpoint
		}
	}()
	rusageLogger, rusageErr := newInstructionRusageLogger(options)
	if rusageErr != nil {
		return "", Result{}, nil, rusageErr
	}
	if rusageLogger != nil {
		defer func() { retErr = errors.Join(retErr, rusageLogger.log(), rusageLogger.close()) }()
	}
	defer func() {
		if current != nil && options.Lifecycle.removeBuilder(retErr != nil, ctx.Err() != nil) {
			retErr = errors.Join(retErr, current.Delete())
		}
	}()
	originalBaseID := builder.FromImageID
	defer func() {
		if effectiveBase != nil {
			*effectiveBase = originalBaseID
		}
	}()
	if output && options.Output.Squash && !options.Output.SquashAll && originalBaseID == "" {
		var err error
		originalBaseID, _, err = commitStoredSnapshotSelected(ctx, builder, builderOptions.SystemContext, builderOptions.Format, true, timestampPolicyFromOptions(options))
		if err != nil {
			return "", Result{}, nil, fmt.Errorf("capture empty squash base: %w", err)
		}
	}
	if builder.FromImageID == "" {
		if err := inheritScratchWorkDir(logical, builder.WorkDir()); err != nil {
			return "", Result{}, nil, fmt.Errorf("inherit scratch working directory: %w", err)
		}
	}
	if err := syncBuilderConfig(current, logical); err != nil {
		return "", Result{}, nil, fmt.Errorf("synchronize base image configuration: %w", err)
	}
	currentRoot := rootBaseline
	_, rootPortable := cacheablePackageRootMetadata(currentRoot)
	// Streamed input is not part of any cache identity, including descendants
	// whose RUN may be hidden inside a component or inherited stage.
	graphDisabled := !rootPortable || options.StreamStdin
	if graphDisabled {
		graphEndpoint = nil
	}

	remainingFilesystem := plannedFilesystemOperationCount(planned)
	var finalCachedImageID string
	var finalCachedManifest digest.Digest
	finalCacheEligible := false
	finalCacheDirect := false
	pendingLinked := false
	cachedAnnotationsChanged := false
	historyOnlyTail := len(planned) == 0
	artifacts := append(slices.Clone(options.ContextArtifacts), options.Store.RunRoot, options.Store.GraphRoot, options.Output.Path, options.CacheLocalDir, options.CacheMountDir)
	if options.ContextPrepared {
		artifacts = nil
	}
	if executor.componentCache != nil {
		artifacts = append(artifacts, executor.componentCache.stagingDir)
	}
	var group *layerGroupState
	groupDepth := 0
	var environmentRevision uint64
	var finishPhase func(string, error)
	defer func() {
		if finishPhase != nil {
			finishPhase("", retErr)
		}
	}()
	for index := 0; index < len(planned); index++ {
		plannedOperation := planned[index]
		historyOperation := plannedOperation
		if plannedOperation.Name == "layer" {
			switch plannedOperation.LayerBoundary {
			case "begin":
				if groupDepth == 0 && !options.Lifecycle.NoLayers {
					var err error
					current, builderOptions, currentManifest, group, err = executor.startLayerGroup(ctx, current, builderOptions, logical)
					if err != nil {
						return "", Result{}, nil, err
					}
					currentRoot = group.root
					pendingLinked = false
					historyOnlyTail = true
					finalCachedImageID, finalCachedManifest = "", ""
					finalCacheEligible = false
				}
				groupDepth++
			case "end":
				if groupDepth == 0 {
					return "", Result{}, nil, errors.New("unmatched layer group end")
				}
				groupDepth--
				if groupDepth == 0 && !options.Lifecycle.NoLayers {
					var err error
					current, builderOptions, currentManifest, currentRoot, err = executor.finishLayerGroup(ctx, current, builderOptions, logical, group)
					if err != nil {
						return "", Result{}, nil, err
					}
					group = nil
					pendingLinked = false
					historyOnlyTail = true
					cachedAnnotationsChanged = false
					finalCachedImageID, finalCachedManifest = "", ""
					finalCacheEligible = false
				}
			default:
				return "", Result{}, nil, errors.New("invalid layer group boundary")
			}
			graphEndpoint = nil
			graphBarrier = true
			continue
		}
		progress.step(index+2, plannedOperation.Instruction)
		componentFilesystemChanged := true
		if err := rusageLogger.log(); err != nil {
			return "", Result{}, nil, err
		}
		if err := ctx.Err(); err != nil {
			return "", Result{}, nil, err
		}
		attributes := OperationProgress{Stage: progress.prefix, Operation: index + 2, Instruction: plannedOperation.Name, Phase: "prepare"}
		_, finishPhase = startOperationProgress(ctx, options.Progress, attributes)
		// Entitlements are request authorization, not cache inputs. Check them
		// before lowering and before any instruction-cache lookup.
		deviceCache, err := runDeviceCacheForPlannedOperation(plannedOperation, options.RunControls)
		if err != nil {
			return "", Result{}, nil, fmt.Errorf("operation %d: load CDI devices: %w", index+1, err)
		}
		if err := authorizePlannedOperation(plannedOperation, executor.allowedEntitlements, deviceCache); err != nil {
			return "", Result{}, nil, fmt.Errorf("operation %d: %w", index+1, err)
		}
		platformString := platforms.Format(platform)
		operations, err := lowerPlannedGraphOperation(plannedOperation, aliases, images, store, platformString, executor.resolvedBases, logical, cacheMountID)
		if err != nil {
			return "", Result{}, nil, fmt.Errorf("operation %d: %w", index+1, err)
		}
		if options.Lifecycle.NoLayers {
			for index, operation := range operations {
				operations[index] = withoutLinkedLayers(operation)
			}
		}
		for operationIndex, lowered := range operations {
			if run, ok := lowered.(Run); ok {
				if options.StreamStdin {
					run.Stdin = os.Stdin
				}
				run.workerDirectory = options.workerDirectory
				run.ContextIgnoreFile = options.IgnoreFile
				run.contextPrepared = options.ContextPrepared

				run.cacheLockRoot = store.GraphRoot()
				if options.CacheMountDir != "" {
					run.cacheLockRoot = options.CacheMountDir
				}
				run.Devices, _ = applyRunDeviceEntitlementAliases(run.Devices, executor.allowedEntitlements)
				run.SecretSpecs = slices.Clone(options.Secrets)
				run.SSHSpecs = slices.Clone(options.SSH)
				run.Env = mergePredefinedProxyEnvironment(run.Env, options.ProxyArgs, plannedOperation.DeclaredProxyArguments, plannedOperation.ShadowedProxyArguments)
				operations[operationIndex] = run
			} else if copied, ok := lowered.(Copy); ok {
				copied.IgnoreFile = options.IgnoreFile
				operations[operationIndex] = copied
			} else if added, ok := lowered.(Add); ok {
				added.IgnoreFile = options.IgnoreFile
				operations[operationIndex] = added
			}
		}
		parentLayerCount := len(current.OCIv1.RootFS.DiffIDs)
		linkedLayerStart := len(current.AppendedLinkedLayers)
		var cacheKey digest.Digest
		cacheHit := false
		var inputDigest digest.Digest
		inputApplied := false
		var preparedRun *preparedRunInput
		finalFilesystemOperation := remainingFilesystem == 1
		if graphBarrier && !graphDisabled {
			currentRoot, err = capturePackageRootMetadata(store, current)
			if err != nil {
				return "", Result{}, nil, err
			}
			if _, portable := cacheablePackageRootMetadata(currentRoot); !portable {
				graphDisabled = true
				graphEndpoint = nil
			}
		}
		cacheable := !graphDisabled && groupDepth == 0 && !options.Lifecycle.NoLayers && allowInstructionCache && remainingFilesystem > 0 && len(operations) == 1
		if cacheable {
			switch operation := operations[0].(type) {
			case Run:
				if operation.Stdin != nil || hasWritableContextBindMount(operation.Mounts) || hasLiveHostMount(operation.Mounts) || len(options.RunControls.Volumes) != 0 {
					cacheable = false
					break
				}
				if executor.instructionRuntimeErr != nil {
					executor.runtimeCacheWarning.Do(func() {
						_, _ = fmt.Fprintf(os.Stderr, "coopr: RUN instruction cache disabled: %v\n", executor.instructionRuntimeErr)
					})
					cacheable = false
					break
				}
				adapter := executor.nativeBuilder(current, builderOptions)
				prepared, prepareErr := prepareRunInput(ctx, adapter, options.ContextDir, artifacts, operation)
				if prepareErr != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d prepare RUN inputs: %w", index+1, prepareErr)
				}
				preparedRun = &prepared
				defer func() {
					if prepared.cleanup != nil {
						retErr = errors.Join(retErr, prepared.cleanup())
					}
				}()
			case WorkDir:
			case Copy, Add, copyFromImageOperation:
				// Validate authored checksums before preparing a graph parent.
				if pinned, declared, digestErr := pinnedHTTPAddInputDigest(operation); digestErr != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d: %w", index+1, digestErr)
				} else if declared {
					inputDigest = pinned
				}
			default:
				cacheable = false
			}
		}
		if cacheable {
			// Buildah measures COPY/ADD while applying the native stream once.
			// Establish the complete pre-operation parent first: a later barrier
			// checkpoint must never absorb this operation's bytes into its parent.
			if graphEndpoint == nil {
				// A non-graph operation is an explicit immutable barrier. Commit
				// its complete state before exposing a dependency to the solver.
				if graphBarrier {
					if err := syncBuilderConfig(current, logical); err != nil {
						return "", Result{}, nil, err
					}
					replacement, id, manifest, checkpointRoot, checkpointErr := checkpointPreservingPackageRootSelected(ctx, store, current, builderOptions, pendingLinked || historyOnlyTail, timestampPolicyFromOptions(options), nil, options.Lifecycle.KeepIntermediate)
					if checkpointErr != nil {
						return "", Result{}, nil, checkpointErr
					}
					current, currentManifest = replacement, manifest
					currentRoot = checkpointRoot
					builderOptions.FromImage = id
					pendingLinked = false
				}
				boundary, boundaryErr := instructionGraphBoundary(current, currentRoot, platform)
				if boundaryErr != nil {
					return "", Result{}, nil, boundaryErr
				}
				graphEndpoint = executor.instructionSolver.source(boundary, instructionSolverResult{Entry: instructionCacheEntry{ImageID: current.FromImageID, ManifestDigest: currentManifest, RootMetadata: currentRoot}}, graphBarrier || options.NoCache)
				graphBarrier = false
			}
			graphEndpoint, err = executor.instructionSolver.pinCompletedGraphParent(current, currentRoot, platform, graphEndpoint, options.NoCache)
			if err != nil {
				return "", Result{}, nil, fmt.Errorf("operation %d completed graph parent: %w", index+1, err)
			}
			// An opaque boundary can commit layers before this instruction.
			// Its result history starts after that completed parent, not after
			// the mutable builder seen at the beginning of the iteration.
			parentLayerCount = len(current.OCIv1.RootFS.DiffIDs)
			linkedLayerStart = len(current.AppendedLinkedLayers)
			switch operation := operations[0].(type) {
			case Copy, Add, copyFromImageOperation:
				if inputDigest == "" {
					adapter := executor.nativeBuilder(current, builderOptions)
					inputDigest, err = applyCopyAddWithDigestContext(ctx, adapter, options.ContextDir, artifacts, operation)
					inputApplied = err == nil
				}
				if err != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d: %w", index+1, err)
				}
			}
			var resolvedInputs []instructionCacheResolvedInput
			var resolvedInputsComplete bool
			if preparedRun != nil {
				resolvedInputs = preparedRun.resolved
				resolvedInputsComplete = preparedRun.complete
			}
			deviceIdentity, deviceErr := cacheRunDeviceIdentity(plannedOperation, options.RunControls, executor.allowedEntitlements)
			if deviceErr != nil {
				return "", Result{}, nil, deviceErr
			}
			if deviceIdentity != "" {
				resolvedInputs = append(resolvedInputs, instructionCacheResolvedInput{Kind: "devices", Identity: deviceIdentity.String()})
			}
			var cacheRoot *PackageRootMetadata
			if captureRoot {
				cacheRoot = currentRoot
			}
			// Cache filesystem inputs rather than the checkpoint's creation time.
			// Fresh scratch builders have no committed RootFS yet.
			cacheParent := "empty"
			if current.FromImageID != "" {
				cacheParent, err = rootFSIdentity(current.OCIv1.RootFS)
				if err != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d cache parent: %w", index+1, err)
				}
			}
			cacheInput := instructionCacheInput{
				ParentRootFS: cacheParent, Logical: logical, Operation: plannedOperation,
				Platform: current.OCIv1.Platform, Isolation: builderOptions.Isolation.String(), Runtime: executor.instructionRuntime,
				Format: executor.options.Output.Format, InputDigest: inputDigest,
				ResolvedInputs: resolvedInputs, ResolvedInputsComplete: resolvedInputsComplete,
				RootMetadata: cacheRoot,
				Timestamp:    options.Timestamp, SourceDateEpoch: options.SourceDateEpoch, RewriteTimestamp: options.RewriteTimestamp,
				AddHosts:      slices.Clone(options.AddHosts),
				RunControls:   options.RunControls,
				CompatVolumes: options.Lifecycle.CompatVolumes,
			}
			historyOperation = canonicalInstructionCacheOperation(cacheInput.Operation, cacheInput.ResolvedInputs, cacheInput.ResolvedInputsComplete)
			cacheKey, cacheable, err = instructionGraphOperationKeyWithExecutor(executor, cacheInput)
			if err != nil {
				return "", Result{}, nil, fmt.Errorf("operation %d cache key: %w", index+1, err)
			}
			if cacheable && finalFilesystemOperation {
				finalCacheEligible = true
				finalCacheDirect = index == len(planned)-1
			}

		}
		finishPhase("", nil)
		finishPhase = nil
		if cacheable {
			attributes.Phase = "lookup"
			_, finishPhase = startOperationProgress(ctx, options.Progress, attributes)
			cacheKey = instructionGraphRestorationKey(cacheKey, parentLayerCount)
			activeSolve, err = executor.instructionSolver.begin(ctx, graphEndpoint, cacheKey, plannedOperation.Name, options.NoCache)
			if err != nil {
				return "", Result{}, nil, fmt.Errorf("operation %d graph cache: %w", index+1, err)
			}
			cacheEntry := instructionCacheEntry{}
			if activeSolve.result != nil {
				cacheEntry = activeSolve.result.Entry
			}
			if activeSolve.request != nil {
				parent := activeSolve.request.parent
				if err := verifyInstructionParent(ctx, store, builderOptions.SystemContext, current, parent); err != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d selected graph parent: %w", index+1, err)
				}
			}

			cachedImageID := cacheEntry.ImageID
			if cachedImageID != "" && cacheEntry.RootMetadata == nil {
				return "", Result{}, nil, errors.New("graph checkpoint is missing root metadata")
			}
			if cachedImageID != "" {

				uncachedMetadata := cachedMetadataReplacement{
					ParentDiffIDs: slices.Clone(current.OCIv1.RootFS.DiffIDs),
					OCIBase:       slices.Clone(current.OCIv1.History),
					DockerBase:    slices.Clone(current.Docker.History),
					Pending:       slices.Clone(current.PrependedEmptyLayers),
					Annotations:   current.Annotations(),
				}
				if builderOptions.Format != define.OCIv1ImageManifest {
					// Docker schema 2 cannot retain manifest annotations.
					uncachedMetadata.Annotations = nil
				}
				if err := current.Delete(); err != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d delete cache-replaced builder: %w", index+1, err)
				}
				selectedCacheBase, selectErr := oci.SelectedStoredImage(ctx, store, cachedImageID, cacheEntry.ManifestDigest)
				if selectErr != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d select instruction cache manifest %s: %w", index+1, cacheEntry.ManifestDigest, selectErr)
				}
				builderOptions.FromImage = selectedCacheBase
				builderOptions.PullPolicy = define.PullNever
				builderOptions.Container = executor.builderContainerName("cache")
				cacheBuilderOptions := builderOptions
				// Opening a checkpoint must not replace its base provenance with
				// the internal cache image's name and digest.
				cacheBuilderOptions.PreserveBaseImageAnns = true
				current, err = upstream.NewBuilder(ctx, store, cacheBuilderOptions)
				if err != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d restore instruction cache %s: %w", index+1, cachedImageID, err)
				}
				current.FromImage = cachedImageID
				current.FromImageID = cachedImageID
				builderOptions.FromImage = cachedImageID
				currentManifest = cacheEntry.ManifestDigest
				if err := adoptCommittedConfig(ctx, store, cachedImageID, builderOptions.SystemContext, logical); err != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d cached config: %w", index+1, err)
				}
				createdBy, _ := plannedOperationHistory(historyOperation, operations)
				// Buildah assigns this annotation at commit. It describes the
				// cached instruction result, not an inherited caller input.
				if created, ok := current.Annotations()[v1.AnnotationCreated]; ok {
					if uncachedMetadata.Annotations == nil {
						uncachedMetadata.Annotations = make(map[string]string)
					}
					uncachedMetadata.Annotations[v1.AnnotationCreated] = created
				}
				cachedAnnotationsChanged = !maps.Equal(current.Annotations(), uncachedMetadata.Annotations)
				replaced, replaceErr := replaceGraphCachedMetadata(current, uncachedMetadata, createdBy, activeSolve.result.ParentLayers)
				if replaceErr != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d cached history: %w", index+1, replaceErr)
				}
				if replaced {
					finalCachedImageID = ""
					finalCachedManifest = ""
					historyOnlyTail = true
				}
				if err := restorePackageRootMetadata(store, current, cacheEntry.RootMetadata); err != nil {
					return "", Result{}, nil, fmt.Errorf("operation %d cached root metadata: %w", index+1, err)
				}
				currentRoot = cacheEntry.RootMetadata
				cacheHit = true
				progress.cache(cachedImageID)
				if index < len(planned)-1 {
					progress.image(cachedImageID)
				}
				if finalFilesystemOperation && !replaced {
					finalCachedImageID = cachedImageID
					finalCachedManifest = cacheEntry.ManifestDigest
				}
			}
		}
		if finishPhase != nil {
			outcome := "miss"
			if cacheHit {
				outcome = "hit"
			}
			finishPhase(outcome, nil)
			finishPhase = nil
		}
		if !cacheHit {
			attributes.Phase = "execute"
			_, finishPhase = startOperationProgress(ctx, options.Progress, attributes)
		}
		for _, operation := range operations {
			if operation == nil {
				return "", Result{}, nil, fmt.Errorf("operation %d is nil", index+1)
			}
			if !cacheHit && !inputApplied {
				if component, ok := operation.(componentGraphOperation); ok {
					var componentEndpoint *instructionVertex
					replacement, err := executor.applyComponentOperation(ctx, current, &builderOptions, logical, platform, component.planned, progress, componentAdoptionContext{delivery: delivery, grouped: groupDepth > 0, manifest: &currentManifest, effectiveBase: &originalBaseID, lineage: retainsCaller, graphParent: graphEndpoint, graphOutput: &componentEndpoint})
					if err != nil {
						return "", Result{}, nil, fmt.Errorf("operation %d: %w", index+1, err)
					}
					if replacement == nil {
						return "", Result{}, nil, fmt.Errorf("operation %d: component returned a nil builder", index+1)
					}
					current = replacement
					graphEndpoint = componentEndpoint
					graphBarrier = componentEndpoint == nil
					{
						// The continuation is already committed; do not retain
						// the caller's manifest or root metadata after adoption.
						rootBaseline, err = capturePackageRootMetadata(store, current)
						if err != nil {
							return "", Result{}, nil, err
						}
						currentRoot = rootBaseline
					}
				} else {
					adapter := executor.nativeBuilder(current, builderOptions)
					if preparedRun != nil {
						err = preparedRun.operation.apply(adapter, preparedRun.contextDir)
					} else {
						err = applyOperationWithContextContext(ctx, adapter, options.ContextDir, artifacts, operation)
					}
					if err != nil {
						operationErr := fmt.Errorf("operation %d: %w", index+1, err)
						var status interface{ ExitCode() int }
						if len(fileExports) != 0 && plannedOperation.Name == "run" && ctx.Err() == nil && !errors.Is(err, ErrWorkerWaitIncomplete) && errors.As(err, &status) && status.ExitCode() > 0 {
							receipts, exportErr := exportBuilderFiles(ctx, store, current, fileExports, timestampPolicyFromOptions(options))
							return "", Result{Exports: receipts}, nil, errors.Join(operationErr, exportErr)
						}
						return "", Result{}, nil, operationErr
					}
				}
			}
			if err := trackConfigOperation(logical, operation); err != nil {
				return "", Result{}, nil, fmt.Errorf("operation %d config: %w", index+1, err)
			}
			if !cacheHit && linkedCopyOrAdd(operation) {
				pendingLinked = true
			}
		}
		if plannedOperation.Name == "component" && returnEnvironment != nil {
			if plannedOperation.ComponentBoundary == nil {
				return "", Result{}, nil, fmt.Errorf("operation %d component has no authored boundary", index+1)
			}
			environment, err := imageEnvironment(logical)
			if err != nil {
				return "", Result{}, nil, err
			}
			request := componentReturnRequest{Boundary: *plannedOperation.ComponentBoundary, Environment: environment, Executed: slices.Clone(planned[:index+1]), Revision: environmentRevision}
			reply, err := returnEnvironment(ctx, request)
			if err != nil {
				return "", Result{}, nil, fmt.Errorf("operation %d component return: %w", index+1, err)
			}
			if err := validateComponentReturnReply(request, reply); err != nil {
				return "", Result{}, nil, err
			}
			if err := executor.adoptComponentContinuation(reply, aliases, images); err != nil {
				return "", Result{}, nil, err
			}
			planned = reply.Operations
			environmentRevision = reply.Revision
			progress.total = len(planned) + 1
			remainingFilesystem = plannedFilesystemOperationCount(planned[index:])
			finalFilesystemOperation = remainingFilesystem == 1
		}
		if plannedOperation.Name == "component" {
			componentFilesystemChanged, err = componentBuilderHasFilesystemChanges(store, current)
			if err != nil {
				return "", Result{}, nil, fmt.Errorf("operation %d: %w", index+1, err)
			}
		}
		if !cacheHit {
			createdBy, record := plannedOperationHistory(historyOperation, operations)
			switch {
			case !record:
			case options.Lifecycle.NoLayers:
				if index < len(planned)-1 {
					current.AddPrependedEmptyLayer(historyTimestamp(timestampPolicyFromOptions(options)), createdBy, "", "")
				} else {
					current.SetCreatedBy(createdBy)
				}
				historyOnlyTail = plannedFilesystemOperationCount(planned) == 0
			case isPlannedFilesystemOperation(plannedOperation) && componentFilesystemChanged:
				if pendingLinked {
					for linkedIndex := linkedLayerStart; linkedIndex < len(current.AppendedLinkedLayers); linkedIndex++ {
						current.AppendedLinkedLayers[linkedIndex].History.CreatedBy = createdBy
					}
				} else {
					current.SetCreatedBy(createdBy)
				}
				historyOnlyTail = false
			case isPlannedFilesystemOperation(plannedOperation):
				current.AddPrependedEmptyLayer(historyTimestamp(timestampPolicyFromOptions(options)), createdBy, "", "")
				historyOnlyTail = true
			case createdBy != "":
				current.AddPrependedEmptyLayer(historyTimestamp(timestampPolicyFromOptions(options)), createdBy, "", "")
				historyOnlyTail = true
				// A cached final filesystem instruction is only a base for this
				// metadata tail.  Exporting it directly would drop these entries.
				finalCachedImageID = ""
				finalCachedManifest = ""
			}
		}
		if cacheHit {
			// A filesystem snapshot may carry older output-only metadata.
			// Keep the current logical config authoritative for later operations.
			if err := syncBuilderConfig(current, logical); err != nil {
				return "", Result{}, nil, fmt.Errorf("operation %d cached config sync: %w", index+1, err)
			}
		}
		if preparedRun != nil && preparedRun.cleanup != nil {
			if err := preparedRun.cleanup(); err != nil {
				return "", Result{}, nil, fmt.Errorf("operation %d remove RUN context snapshot: %w", index+1, err)
			}
			preparedRun.cleanup = nil
		}
		if isPlannedFilesystemOperation(plannedOperation) {
			remainingFilesystem--
			actualRoot, captureErr := capturePackageRootMetadata(store, current)
			if captureErr != nil {
				return "", Result{}, nil, captureErr
			}
			currentRoot = actualRoot
			_, rootPortable := cacheablePackageRootMetadata(actualRoot)
			if !rootPortable {
				// Native execution remains valid even when cache snapshots cannot
				// represent the resulting root attributes. Do not advertise this
				// operation or later descendants as reusable graph results.
				if activeSolve != nil {
					activeSolve.abort()
					activeSolve = nil
				}
				graphDisabled = true
				graphEndpoint = nil
				cacheable = false
				finalCacheEligible = false
				finalCacheDirect = false
			}
			checkpointForConfigTail := finalFilesystemOperation && finalCacheEligible && index < len(planned)-1
			checkpointForHistory := !options.Lifecycle.NoLayers && filesystemOperationNeedsHistoryCheckpoint(operations)
			if !cacheHit && (cacheable || (index < len(planned)-1 && checkpointForHistory)) {
				var replacement *upstream.Builder
				var checkpointID string
				var checkpointManifest digest.Digest
				var checkpointRoot *PackageRootMetadata
				if err := syncBuilderConfig(current, logical); err != nil {
					return "", Result{}, nil, fmt.Errorf("checkpoint operation %d config sync: %w", index+1, err)
				}
				if err := applyBuilderCheckpointControls(current, options.ImageControls, timestampPolicyFromOptions(options)); err != nil {
					return "", Result{}, nil, fmt.Errorf("checkpoint operation %d metadata: %w", index+1, err)
				}
				priorDiffIDs := slices.Clone(current.OCIv1.RootFS.DiffIDs)
				if rootPortable {
					replacement, checkpointID, checkpointManifest, checkpointRoot, err = checkpointPreservingPackageRootSelected(ctx, store, current, builderOptions, pendingLinked, timestampPolicyFromOptions(options), actualRoot, options.Lifecycle.KeepIntermediate)
				} else {
					replacement, checkpointID, checkpointManifest, err = checkpointSelected(ctx, store, current, builderOptions, pendingLinked, timestampPolicyFromOptions(options), options.Lifecycle.KeepIntermediate)
				}
				if err != nil {
					return "", Result{}, nil, fmt.Errorf("checkpoint operation %d: %w", index+1, err)
				}
				progress.image(checkpointID)
				current = replacement
				currentManifest = checkpointManifest
				cachedAnnotationsChanged = false
				currentRoot = checkpointRoot
				pendingLinked = false
				builderOptions.FromImage = checkpointID
				if err := adoptCommittedConfig(ctx, store, checkpointID, builderOptions.SystemContext, logical); err != nil {
					return "", Result{}, nil, fmt.Errorf("checkpoint operation %d config: %w", index+1, err)
				}
				if !cacheable && !graphDisabled && graphEndpoint != nil && !slices.Equal(priorDiffIDs, current.OCIv1.RootFS.DiffIDs) {
					// A history checkpoint can materialize an empty native layer,
					// including after a metadata-only component on scratch. The
					// ready builder then needs this actual completed parent rather
					// than the component's pre-checkpoint image.
					boundary, err := instructionGraphBoundary(current, currentRoot, platform)
					if err != nil {
						return "", Result{}, nil, fmt.Errorf("checkpoint operation %d graph boundary: %w", index+1, err)
					}
					force := options.NoCache
					for ancestor := graphEndpoint; ancestor != nil; ancestor = ancestor.parent {
						force = force || ancestor.ignore
					}
					graphEndpoint = executor.instructionSolver.source(boundary, instructionSolverResult{Entry: instructionCacheEntry{ImageID: checkpointID, ManifestDigest: checkpointManifest, RootMetadata: checkpointRoot}}, force)
				}
				if cacheable {
					graphResult := &instructionSolverResult{Entry: instructionCacheEntry{ImageID: checkpointID, ManifestDigest: checkpointManifest, RootMetadata: checkpointRoot}, ParentLayers: parentLayerCount}
					if err := activeSolve.finish(graphResult); err != nil {
						return "", Result{}, nil, fmt.Errorf("operation %d graph result: %w", index+1, err)
					}
					graphEndpoint = activeSolve.vertex
					activeSolve = nil
					if finalFilesystemOperation {
						finalCachedImageID, finalCachedManifest = checkpointID, checkpointManifest
					}
				}
				if checkpointForConfigTail {
					finalCachedImageID = checkpointID
					finalCachedManifest = checkpointManifest
				}
			}
		}
		if cacheHit && activeSolve != nil {
			graphEndpoint = activeSolve.vertex
			activeSolve.cancel()
			activeSolve = nil
		}
		if isPlannedFilesystemOperation(plannedOperation) && !cacheable && plannedOperation.Name != "component" {
			graphEndpoint = nil
			graphBarrier = true
		}
		if finishPhase != nil {
			finishPhase("", nil)
			finishPhase = nil
		}
	}
	if groupDepth != 0 {
		return "", Result{}, nil, errors.New("unclosed layer group")
	}
	var err error
	root, retErr = capturePackageRootMetadata(store, current)
	if retErr != nil {
		return "", Result{}, nil, retErr
	}
	if !captureRoot {
		if _, portable := cacheablePackageRootMetadata(root); !portable {
			root = nil
		}
	}
	// Buildah/Podman define --timestamp as having no image effect for a stage
	// whose only instruction is FROM. SOURCE_DATE_EPOCH still rewrites the
	// output image's creation metadata.
	unchangedBase := len(planned) == 0 && current.FromImageID != "" && options.SourceDateEpoch == nil && !options.RewriteTimestamp && !options.ImageControls.HasChanges()
	if output && options.Output.Path != "" {
		_, finishExport := startOperationProgress(ctx, options.Progress, OperationProgress{Stage: progress.prefix, Instruction: "image", Phase: "export"})
		defer func() { finishExport("", retErr) }()
		var committed Result
		var metadataProvenance []byte
		var err error
		if unchangedBase {
			selected := optionalDigest(baseManifest)
			compatible, compatibilityErr := storedImageMatchesOutputFormat(ctx, store, current.FromImageID, options.Output.Format, builderOptions.SystemContext, selected)
			if compatibilityErr != nil {
				return "", Result{}, nil, fmt.Errorf("inspect unchanged base image format: %w", compatibilityErr)
			}
			if compatible {
				if options.Output.BlobDirectory == "" && (options.Output.DisableCompression || (options.Output.CompressionFormat == "" && options.Output.CompressionLevel == nil && options.Output.ForceCompression == nil)) {
					committed, err = exportStoredImageVariantRaw(ctx, store, current.FromImageID, options.Output, builderOptions.SystemContext, selected)
				} else {
					committed, err = copyStoredOutputSelected(ctx, store, current.FromImageID, options.Output, builderOptions.SystemContext, selected)
				}
				if errors.Is(err, errRetainedStorageBlobUnavailable) {
					committed, err = copyStoredOutputSelected(ctx, store, current.FromImageID, options.Output, builderOptions.SystemContext, selected)
				}
				if err == nil {
					err = oci.SetLayoutCreatedAnnotation(ctx, committed.Layout, options.SourceDateEpoch)
				}
				if err != nil {
					return "", Result{}, nil, err
				}
				*logical = *baseLogical.Continue()
				committed, err = executor.finalizeOutput(ctx, committed, originalBaseID, builderOptions, logical)
				return committed.ImageID, committed, root, err
			}
		}
		if historyOnlyTail {
			// Buildah otherwise annotates the first metadata history entry with
			// the internal instruction-cache image name used as the base.
			current.FromImage = current.FromImageID
		}
		preserveMetadataBase := historyOnlyTail && !cachedAnnotationsChanged && current.FromImageID != "" && currentManifest != "" && options.Timestamp == nil && options.SourceDateEpoch == nil && !options.RewriteTimestamp && !options.ImageControls.HasChanges()
		if preserveMetadataBase {
			filesystemChanged, changeErr := componentBuilderHasFilesystemChanges(store, current)
			if changeErr != nil {
				return "", Result{}, nil, fmt.Errorf("inspect metadata-only filesystem changes: %w", changeErr)
			}
			preserveMetadataBase = !filesystemChanged
		}
		if preserveMetadataBase {
			selected := optionalDigest(currentManifest)
			compatible, compatibilityErr := storedImageMatchesOutputFormat(ctx, store, current.FromImageID, options.Output.Format, builderOptions.SystemContext, selected)
			if compatibilityErr != nil && !errors.Is(compatibilityErr, os.ErrNotExist) {
				return "", Result{}, nil, fmt.Errorf("inspect metadata-only base image format: %w", compatibilityErr)
			}
			if compatibilityErr == nil && compatible {
				if options.Output.DisableCompression {
					committed, err = exportStoredImageVariantRaw(ctx, store, current.FromImageID, options.Output, builderOptions.SystemContext, selected)
				} else {
					committed, err = copyStoredOutputSelected(ctx, store, current.FromImageID, options.Output, builderOptions.SystemContext, selected)
				}
				if errors.Is(err, errRetainedStorageBlobUnavailable) {
					committed = Result{}
					err = nil
				} else if err == nil {
					if builderOptions.Format == define.Dockerv2ImageManifest {
						provenance := current.Docker
						provenance.History = append(slices.Clone(provenance.History), dockerHistory(current.PrependedEmptyLayers)...)
						metadataProvenance, err = json.Marshal(provenance)
					} else {
						provenance := current.OCIv1
						provenance.History = append(slices.Clone(provenance.History), current.PrependedEmptyLayers...)
						metadataProvenance, err = json.Marshal(provenance)
					}
				}
			}
		}
		if committed.Layout != "" {
			// The logical configuration is reconciled below while the exact
			// filesystem descriptors from the selected base remain untouched.
		} else if finalCachedImageID != "" {
			committed, err = copyStoredOutputSelected(ctx, store, finalCachedImageID, options.Output, builderOptions.SystemContext, optionalDigest(finalCachedManifest))
		} else if finalCacheEligible && finalCacheDirect {
			var storedImageID string
			var storedManifest digest.Digest
			storedImageID, storedManifest, err = commitStoredSnapshotSelected(ctx, current, builderOptions.SystemContext, builderOptions.Format, pendingLinked || historyOnlyTail, timestampPolicyFromOptions(options))
			if err == nil {
				committed, err = copyStoredOutputSelected(ctx, store, storedImageID, options.Output, builderOptions.SystemContext, optionalDigest(storedManifest))
			}
		} else {
			committed, err = commitOutput(ctx, store, current, options.Output, builderOptions.SystemContext, pendingLinked || historyOnlyTail, timestampPolicyFromOptions(options), options.ImageControls)
		}
		if err != nil {
			return "", Result{}, nil, err
		}
		committed, err = executor.reconcileOutputConfig(ctx, committed, builderOptions.SystemContext, logical, historyOnlyTail, metadataProvenance)
		if err != nil {
			return "", Result{}, nil, err
		}
		committed, err = executor.finalizeOutput(ctx, committed, originalBaseID, builderOptions, logical)
		return committed.ImageID, committed, root, err
	}
	if unchangedBase {
		*logical = *baseLogical.Continue()
		return current.FromImageID, Result{ManifestDigest: baseManifest.String()}, root, nil
	}
	// Metadata operations may reorder Buildah's incremental ENV updates. Replay
	// the complete logical configuration before committing a changed stage.
	if finalCachedImageID == "" || !finalCacheDirect {
		if err := syncBuilderConfig(current, logical); err != nil {
			return "", Result{}, nil, fmt.Errorf("synchronize intermediate image configuration: %w", err)
		}
	}
	if finalCachedImageID != "" && finalCacheDirect {
		imageID = finalCachedImageID
		result.ManifestDigest = finalCachedManifest.String()
	} else if finalCacheEligible && finalCacheDirect {
		var manifestDigest digest.Digest
		imageID, manifestDigest, err = commitStoredSnapshotSelected(ctx, current, builderOptions.SystemContext, builderOptions.Format, pendingLinked || historyOnlyTail, timestampPolicyFromOptions(options))
		result.ManifestDigest = manifestDigest.String()
	} else {
		commitOptions := upstream.CommitOptions{
			PreferredManifestType: builderOptions.Format,
			EmptyLayerIfEmptyDiff: keepEmptyFilesystemLayer(builderOptions.Format),
			OmitLayerHistoryEntry: pendingLinked || historyOnlyTail,
			SystemContext:         builderOptions.SystemContext,
		}
		timestampPolicyFromOptions(options).apply(&commitOptions)
		var manifestDigest digest.Digest
		imageID, _, manifestDigest, err = current.Commit(ctx, nil, commitOptions)
		result.ManifestDigest = manifestDigest.String()
	}
	if err != nil {
		return "", Result{}, nil, fmt.Errorf("commit intermediate stage: %w", err)
	}
	if err := adoptCommittedConfig(ctx, store, imageID, builderOptions.SystemContext, logical); err != nil {
		return "", Result{}, nil, fmt.Errorf("reconcile intermediate stage config: %w", err)
	}
	return imageID, result, root, nil
}

// plannedOperationHistory renders stable, user-facing history in the same
// instruction-oriented style used by modern Docker/BuildKit images.  Runtime
// injected proxy values are deliberately absent: only planner-visible ARGs
// can appear in a RUN prefix.
func plannedOperationHistory(operation planner.Operation, lowered []Operation) (string, bool) {
	name := strings.ToUpper(operation.Name)
	if name == "" {
		return "", false
	}
	if name == "RUN" {
		command := historyInstructionArguments(operation.Instruction)
		if len(operation.ArgumentsInScope) == 0 {
			return name + " " + command, true
		}
		names := slices.Sorted(maps.Keys(operation.ArgumentsInScope))
		var prefix strings.Builder
		fmt.Fprintf(&prefix, "RUN |%d", len(names))
		for _, argument := range names {
			fmt.Fprintf(&prefix, " %s=%s", argument, operation.ArgumentsInScope[argument])
		}
		return prefix.String() + " " + command, true
	}
	if len(lowered) == 1 {
		switch value := lowered[0].(type) {
		case Cmd:
			return name + " " + historyJSON([]string(value)), true
		case Entrypoint:
			return name + " " + historyJSON([]string(value)), true
		case Shell:
			return name + " " + historyJSON([]string(value)), true
		case WorkDir:
			return name + " " + string(value), true
		}
	}
	arguments := historyInstructionArguments(operation.Instruction)
	if arguments == "" {
		return name, true
	}
	return name + " " + arguments, true
}

func historyInstructionArguments(instruction definition.Instruction) string {
	if instruction.Name == "arg" && len(instruction.Arguments) > 0 {
		if len(instruction.Arguments) == 1 {
			return instruction.Arguments[0]
		}
		return instruction.Arguments[0] + "=" + instruction.Arguments[1]
	}
	if instruction.Name == "env" || instruction.Name == "label" {
		values := make(map[string]string, len(instruction.Properties)+len(instruction.Arguments)/2)
		for name, value := range instruction.Properties {
			values[name] = value
		}
		for index := 0; index+1 < len(instruction.Arguments); index += 2 {
			values[instruction.Arguments[index]] = instruction.Arguments[index+1]
		}
		fields := make([]string, 0, len(values))
		for _, name := range slices.Sorted(maps.Keys(values)) {
			fields = append(fields, name+"="+values[name])
		}
		return strings.Join(fields, " ")
	}
	var fields []string
	for _, name := range slices.Sorted(maps.Keys(instruction.Properties)) {
		fields = append(fields, "--"+name+"="+instruction.Properties[name])
	}
	for _, child := range instruction.Children {
		if instruction.Name == "component" && child.Name == "arg" && len(child.Arguments) == 2 {
			fields = append(fields, "--build-arg="+child.Arguments[0]+"="+child.Arguments[1])
			continue
		}
		if child.Name == "exclude" || child.Name == "device" {
			for _, argument := range child.Arguments {
				value := argument
				if child.Name == "device" {
					if required, exists := child.Properties["required"]; exists {
						value += ",required=" + required
					}
				}
				fields = append(fields, "--"+child.Name+"="+value)
			}
			continue
		}
		if child.Name != "mount" || len(child.Arguments) != 1 {
			continue
		}
		parts := []string{"type=" + child.Arguments[0]}
		for _, name := range slices.Sorted(maps.Keys(child.Properties)) {
			parts = append(parts, name+"="+child.Properties[name])
		}
		fields = append(fields, "--mount="+strings.Join(parts, ","))
	}
	if len(instruction.Commands) != 0 {
		for _, command := range instruction.Commands {
			if command.Form == "shell" {
				fields = append(fields, "script "+historyJSON(command.Arguments))
			} else {
				fields = append(fields, "exec "+historyJSON(command.Arguments))
			}
		}
	} else if instruction.Form == "exec" {
		fields = append(fields, historyJSON(instruction.Arguments))
	} else {
		fields = append(fields, instruction.Arguments...)
	}
	return strings.Join(fields, " ")
}

func historyJSON(arguments []string) string {
	encoded, err := json.Marshal(arguments)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func lowerPlannedGraphOperation(operation planner.Operation, aliases map[string]string, images map[string]stageState, store storage.Store, platform string, selected map[ResolvedBaseKey]ResolvedImageSource, logical *imageconfig.Config, cacheMountID CacheMountIDResolver) ([]Operation, error) {
	shell, err := logical.Shell([]string{"/bin/sh", "-c"})
	if err != nil {
		return nil, fmt.Errorf("select shell: %w", err)
	}
	resolved := make(map[ResolvedBaseKey]ResolvedImageSource)
	for key, source := range selected {
		if key.Platform == platform {
			resolved[key] = source
		}
	}
	return lowerGraphOperationsWithSelectedImages([]planner.Operation{operation}, aliases, images, store, shell, cacheMountID, resolved)
}

func adoptCommittedConfig(ctx context.Context, store storage.Store, imageID string, system *types.SystemContext, logical *imageconfig.Config) error {
	emitted, err := packageImageConfig(ctx, store, imageID, system)
	if err != nil {
		return err
	}
	image, err := store.Image(imageID)
	if err != nil {
		return fmt.Errorf("inspect executor image layers: %w", err)
	}
	emitted, err = normalizeZeroLayerExecutorConfig(emitted, image.TopLayer == "")
	if err != nil {
		return err
	}
	return logical.AdoptExecutorProvenance(emitted)
}

func normalizeZeroLayerExecutorConfig(raw []byte, provenZeroLayer bool) ([]byte, error) {
	if !provenZeroLayer {
		return raw, nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("decode executor image configuration: %w", err)
	}
	rootRaw, exists := root["rootfs"]
	if !exists {
		return raw, nil
	}
	var rootFS map[string]json.RawMessage
	if err := json.Unmarshal(rootRaw, &rootFS); err != nil {
		return raw, nil
	}
	if _, exists := rootFS["diff_ids"]; exists {
		return raw, nil
	}
	var rootType string
	if err := json.Unmarshal(rootFS["type"], &rootType); err != nil || rootType != "layers" {
		return raw, nil
	}
	var history []v1.History
	if historyRaw, exists := root["history"]; exists {
		if err := json.Unmarshal(historyRaw, &history); err != nil {
			return raw, nil
		}
	}
	for _, entry := range history {
		if !entry.EmptyLayer {
			return raw, nil
		}
	}
	empty, err := json.Marshal([]digest.Digest{})
	if err != nil {
		return nil, err
	}
	rootFS["diff_ids"] = empty
	root["rootfs"], err = json.Marshal(rootFS)
	if err != nil {
		return nil, err
	}
	return json.Marshal(root)
}

func layoutImageHasNoLayers(layout string) (bool, error) {
	root, err := oci.LayoutRoot(layout)
	if err != nil {
		return false, err
	}
	manifestData, err := os.ReadFile(filepath.Join(layout, "blobs", root.Digest.Algorithm().String(), root.Digest.Encoded()))
	if err != nil {
		return false, err
	}
	var manifest v1.Manifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return false, err
	}
	if manifest.SchemaVersion != 2 || manifest.Config.Digest == "" {
		return false, errors.New("committed image manifest is invalid")
	}
	return len(manifest.Layers) == 0, nil
}

type cachedMetadataReplacement struct {
	ParentDiffIDs []digest.Digest
	OCIBase       []v1.History
	DockerBase    []buildahdocker.V2S2History
	Pending       []v1.History
	Annotations   map[string]string
}

// replaceCachedMetadata retains the cached filesystem instruction but
// reconstructs its prefix and annotations from the current, uncached builder. The
// instruction cache intentionally excludes output-only metadata, so a warm
// hit must support metadata being added, removed, or reordered without
// inheriting stale history from the image that originally populated the cache.
func replaceCachedMetadata(builder *upstream.Builder, replacement cachedMetadataReplacement, createdBy string) (bool, error) {
	if builder == nil {
		return false, nil
	}
	diffs := builder.OCIv1.RootFS.DiffIDs
	if len(diffs) < len(replacement.ParentDiffIDs) || !slices.Equal(diffs[:len(replacement.ParentDiffIDs)], replacement.ParentDiffIDs) {
		return false, errors.New("cached image rootfs does not retain the current parent lineage")
	}
	// Buildah intentionally omits history for every descendant of a layered
	// base with no history. Preserve that representation instead of inventing
	// unknown parent entries or rejecting a valid cache result. The exact parent
	// filesystem remains verified above; any recorded ancestry still requires
	// the strict instruction-suffix checks below.
	omitHistory := createdBy != "" && len(replacement.ParentDiffIDs) != 0 &&
		len(replacement.OCIBase) == 0 && len(replacement.DockerBase) == 0 &&
		len(builder.OCIv1.History) == 0 && len(builder.Docker.History) == 0
	var wantOCI []v1.History
	var wantDocker []buildahdocker.V2S2History
	if !omitHistory {
		if len(builder.OCIv1.History) == 0 || len(builder.Docker.History) == 0 {
			return false, errors.New("cached image history is missing its filesystem instruction")
		}
		if len(builder.OCIv1.History) != len(builder.Docker.History) {
			return false, errors.New("cached image OCI and Docker histories have different lengths")
		}
		added := len(diffs) - len(replacement.ParentDiffIDs)
		start := len(builder.OCIv1.History) - 1
		if added == 0 {
			if !builder.OCIv1.History[start].EmptyLayer {
				return false, errors.New("cached instruction has nonempty history without an added filesystem layer")
			}
		} else {
			remaining := added
			for start >= 0 {
				if !builder.OCIv1.History[start].EmptyLayer {
					remaining--
				}
				if remaining == 0 {
					break
				}
				start--
			}
			if start < 0 {
				return false, errors.New("cached instruction history has fewer filesystem layers than its rootfs")
			}
		}
		// One linked instruction may create several layers. Retain its complete
		// suffix, bounded by the actual parent rootfs rather than CreatedBy alone.
		for index := start; index < len(builder.OCIv1.History); index++ {
			ociOperation := builder.OCIv1.History[index]
			dockerOperation := builder.Docker.History[index]
			if createdBy == "" || ociOperation.CreatedBy != createdBy || dockerOperation.CreatedBy != createdBy || ociOperation.EmptyLayer != dockerOperation.EmptyLayer {
				return false, fmt.Errorf("cached image history does not end with the expected instruction %q", createdBy)
			}
		}
		wantOCI = append(slices.Clone(replacement.OCIBase), replacement.Pending...)
		wantOCI = append(wantOCI, builder.OCIv1.History[start:]...)
		wantDocker = append(slices.Clone(replacement.DockerBase), dockerHistory(replacement.Pending)...)
		wantDocker = append(wantDocker, builder.Docker.History[start:]...)
	}

	historyChanged := !slices.EqualFunc(builder.OCIv1.History, wantOCI, equalOCIHistory)
	if builder.Format == define.Dockerv2ImageManifest {
		// The other format's nil/zero timestamp conversion is not a change
		// to the history represented by this image.
		historyChanged = !slices.Equal(builder.Docker.History, wantDocker)
	}
	changed := historyChanged || !maps.Equal(builder.Annotations(), replacement.Annotations)

	if !changed {
		return false, nil
	}
	builder.OCIv1.History = wantOCI
	builder.Docker.History = wantDocker
	builder.ClearAnnotations()
	for key, value := range replacement.Annotations {
		builder.SetAnnotation(key, value)
	}
	if err := builder.Save(); err != nil {
		return false, fmt.Errorf("save restored cached metadata: %w", err)
	}
	return true, nil
}

func preserveLogicalCreated(emitted []byte, logical *imageconfig.Config) ([]byte, error) {
	if logical == nil {
		return emitted, nil
	}
	logicalRaw, err := logical.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var source map[string]json.RawMessage
	if err := json.Unmarshal(logicalRaw, &source); err != nil {
		return nil, err
	}
	created, exists := source["created"]
	if !exists {
		return emitted, nil
	}
	var target map[string]json.RawMessage
	if err := json.Unmarshal(emitted, &target); err != nil {
		return nil, err
	}
	target["created"] = slices.Clone(created)
	return json.Marshal(target)
}

func dockerHistory(history []v1.History) []buildahdocker.V2S2History {
	converted := make([]buildahdocker.V2S2History, 0, len(history))
	for _, entry := range history {
		var created time.Time
		if entry.Created != nil {
			created = *entry.Created
		}
		converted = append(converted, buildahdocker.V2S2History{
			Created: created, CreatedBy: entry.CreatedBy, Author: entry.Author,
			Comment: entry.Comment, EmptyLayer: entry.EmptyLayer,
		})
	}
	return converted
}

func equalOCIHistory(left, right v1.History) bool {
	if left.CreatedBy != right.CreatedBy || left.Author != right.Author || left.Comment != right.Comment || left.EmptyLayer != right.EmptyLayer {
		return false
	}
	if left.Created == nil || right.Created == nil {
		return left.Created == nil && right.Created == nil
	}
	return left.Created.Equal(*right.Created)
}

func filesystemOperationNeedsHistoryCheckpoint(operations []Operation) bool {
	for _, operation := range operations {
		switch operation.(type) {
		case Run, WorkDir, Copy, Add, copyFromImageOperation, componentGraphOperation:
			return true
		}
	}
	return false
}

func trackConfigOperation(logical *imageconfig.Config, operation Operation) error {
	var instruction definition.Instruction
	switch value := operation.(type) {
	case Env:
		instruction = definition.Instruction{Name: "env", Arguments: []string{value.Name, value.Value}}
	case Label:
		instruction = definition.Instruction{Name: "label", Arguments: []string{value.Name, value.Value}}
	case WorkDir:
		instruction = definition.Instruction{Name: "workdir", Arguments: []string{string(value)}}
	case User:
		instruction = definition.Instruction{Name: "user", Arguments: []string{string(value)}}
	case Cmd:
		instruction = definition.Instruction{Name: "cmd", Form: "exec", Arguments: slices.Clone([]string(value))}
	case Entrypoint:
		instruction = definition.Instruction{Name: "entrypoint", Form: "exec", Arguments: slices.Clone([]string(value))}
	case Shell:
		instruction = definition.Instruction{Name: "shell", Arguments: slices.Clone([]string(value))}
	case StopSignal:
		instruction = definition.Instruction{Name: "stopsignal", Arguments: []string{string(value)}}
	case Expose:
		// Expose operations have already passed authored validation or native
		// imported-token normalization. Preserve their canonical port verbatim.
		instruction = definition.Instruction{Name: "expose", Arguments: []string{string(value)}}
	case Volume:
		instruction = definition.Instruction{Name: "volume", Arguments: []string{string(value)}}
	case Maintainer:
		instruction = definition.Instruction{Name: "maintainer", Arguments: []string{string(value)}}
	case Healthcheck:
		instruction = healthcheckInstruction(value)
	case OnBuild:
		instruction = definition.Instruction{Name: "onbuild", Arguments: []string{string(value)}}
	default:
		return nil
	}
	return logical.Apply(instruction)
}

func capturePackageRootMetadata(store storage.Store, builder *upstream.Builder) (metadata *PackageRootMetadata, retErr error) {
	container, err := store.Container(builder.ContainerID)
	if err != nil {
		return nil, fmt.Errorf("inspect package builder container: %w", err)
	}
	layer, err := store.Layer(container.LayerID)
	if err != nil {
		return nil, fmt.Errorf("inspect package builder layer: %w", err)
	}
	mountPoint, err := builder.Mount(builder.MountLabel)
	if err != nil {
		return nil, fmt.Errorf("mount package builder rootfs: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, builder.Unmount())
	}()
	var storageLabel []byte
	if builder.MountLabel == "" {
		// The graphroot is outside the mutable image and supplies the host
		// context inherited when SELinux is unavailable inside a container.
		storageLabel, err = system.Lgetxattr(store.GraphRoot(), "security.selinux")
		if err != nil && !errors.Is(err, system.ENOTSUP) && !errors.Is(err, system.ErrNotSupportedPlatform) {
			return nil, fmt.Errorf("read storage SELinux context: %w", err)
		}
	}
	ambientSELinux := storageAmbientSELinux(builder.MountLabel, storageLabel)
	ambientSELinux, err = mountedAmbientSELinux(mountPoint, store.GraphRoot(), ambientSELinux)
	if err != nil {
		return nil, err
	}
	metadata, err = packageRootMetadataFromMount(mountPoint, layer.UIDMap, layer.GIDMap, builder.MountLabel, ambientSELinux)
	if err != nil {
		return nil, fmt.Errorf("read package builder root metadata: %w", err)
	}
	return metadata, nil
}

func plannedFilesystemOperationCount(operations []planner.Operation) int {
	count := 0
	for _, operation := range operations {
		if isPlannedFilesystemOperation(operation) {
			count++
		}
	}
	return count
}

func isPlannedFilesystemOperation(operation planner.Operation) bool {
	switch operation.Name {
	case "run", "copy", "add", "workdir", "component":
		return true
	default:
		return false
	}
}

// Retain root metadata where a component or explicit group can observe it,
// including previous-stage FROM ancestry. Unrelated ordinary stages keep their
// existing portability and checkpoint policy.
func graphStageNeedsRootMetadata(plan *planner.Plan, id string, observed map[string]bool) bool {
	if observed[id] || (plan != nil && plan.Mode == planner.Invoke) {
		return true
	}
	if plan == nil {
		return false
	}
	stages := map[string]planner.Stage{}
	required := map[string]bool{}
	for _, stage := range plan.Stages {
		stages[stage.ID] = stage
		if stage.Name != "" {
			stages[strings.ToLower(stage.Name)] = stage
		}
		for _, op := range stage.Operations {
			if op.Name == "component" || op.Name == "layer" {
				required[stage.ID] = true
			}
		}
	}
	for current := range required {
		seen := map[string]bool{}
		for !seen[current] {
			seen[current] = true
			stage, ok := stages[current]
			if !ok {
				break
			}
			if stage.ID == id {
				return true
			}
			if stage.Kind != "from" || stage.SourceContext != "" {
				break
			}
			current = strings.ToLower(stage.Source)
		}
	}
	return false
}
