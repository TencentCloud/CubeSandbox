// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package profile validates scheduler profile configuration, compiles plugin
// pipelines and routes requests by instance type and an allow-listed label set.
package profile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/selector/filter"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/selector/plugin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/selector/score"
)

type FilterFailurePolicy string
type ScoreFailurePolicy string
type NoCandidatePolicy string

const (
	FilterFailClosed FilterFailurePolicy = "fail-closed"
	FilterFailOpen   FilterFailurePolicy = "fail-open"

	ScoreDefaultScore ScoreFailurePolicy = "default-score"
	ScoreFailClosed   ScoreFailurePolicy = "fail-closed"
	ScoreSkip         ScoreFailurePolicy = "skip" // legacy compatibility only

	NoCandidateFail    NoCandidatePolicy = "fail"
	NoCandidateBackoff NoCandidatePolicy = "backoff"

	SelectionRandom  = "random"  // top_n 内按分数加权随机
	SelectionSpread  = "spread"  // top_n 内确定性选取运行沙箱数最少的节点
	SelectionHighest = "highest" // 严格选取评分最高的节点
)

var mandatoryGuardNames = []string{"node_safety", "cpu", "mem", "disk", "template_locality", "runtime_offered", "realtime_create_num"}

type FilterPlugin struct {
	Name     string
	Selector filter.Selector
	Failure  FilterFailurePolicy
	// Observer is the plugin-duration series for this binding, resolved once
	// at compile time. Nil when the metric registry hook is not installed
	// (unit tests that build plugins by hand); callers then fall back to a
	// label lookup.
	Observer prometheus.Observer
}

type ScorePlugin struct {
	Name         string
	Selector     score.Selector
	Weight       float64
	Failure      ScoreFailurePolicy
	DefaultScore float64
	ForceEnabled bool
	// Observer is the plugin-duration series for this binding. See FilterPlugin.
	Observer prometheus.Observer
}

type Pipeline struct {
	Name        string
	Guards      []FilterPlugin
	Filters     []FilterPlugin
	Scores      []ScorePlugin
	TopN        int
	Selection   string
	NoCandidate NoCandidatePolicy
}

type compiledRoute struct {
	instanceTypes []*regexp.Regexp
	labels        map[string]string
	pipeline      *Pipeline
}

type Set struct {
	routes   []compiledRoute
	fallback *Pipeline
	closers  []io.Closer

	lifecycleMu sync.Mutex
	references  int
	retired     bool
	closeOnce   sync.Once
}

func Compile(ctx context.Context, cfg *config.Config, registry *plugin.Registry) (_ *Set, err error) {
	if cfg == nil || cfg.Scheduler == nil {
		return nil, errors.New("scheduler config is nil")
	}
	if registry == nil {
		return nil, errors.New("scheduler plugin registry is nil")
	}
	set := &Set{}
	defer func() {
		if err != nil {
			_ = set.Close()
		}
	}()
	if len(cfg.Scheduler.Profiles) == 0 {
		legacy, compileErr := compileLegacy(ctx, cfg.Scheduler, registry, set)
		if compileErr != nil {
			return nil, fmt.Errorf("compile legacy scheduler profile: %w", compileErr)
		}
		set.fallback = legacy
		return set, nil
	}

	allowedLabels := make(map[string]struct{}, len(cfg.Scheduler.ProfileRouteLabelKeys))
	for _, key := range cfg.Scheduler.ProfileRouteLabelKeys {
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, errors.New("scheduler profile_route_label_keys contains an empty key")
		}
		if _, duplicate := allowedLabels[key]; duplicate {
			return nil, fmt.Errorf("duplicate scheduler profile route label key %q", key)
		}
		allowedLabels[key] = struct{}{}
	}

	seenNames := make(map[string]struct{}, len(cfg.Scheduler.Profiles))
	defaultSeen := false
	for index := range cfg.Scheduler.Profiles {
		profileConf := cfg.Scheduler.Profiles[index]
		name := strings.TrimSpace(profileConf.Name)
		if name == "" {
			return nil, fmt.Errorf("scheduler profile at index %d has an empty name", index)
		}
		nameKey := strings.ToLower(name)
		if _, duplicate := seenNames[nameKey]; duplicate {
			return nil, fmt.Errorf("duplicate scheduler profile name %q", name)
		}
		seenNames[nameKey] = struct{}{}
		pipeline, compileErr := compileProfile(ctx, cfg.Scheduler, profileConf, registry, set)
		if compileErr != nil {
			return nil, fmt.Errorf("compile scheduler profile %q: %w", name, compileErr)
		}
		if profileConf.Default {
			if defaultSeen {
				return nil, errors.New("multiple default scheduler profiles configured")
			}
			if len(profileConf.Route.InstanceTypes) != 0 || len(profileConf.Route.Labels) != 0 {
				return nil, fmt.Errorf("default scheduler profile %q must not define a route", name)
			}
			defaultSeen = true
			set.fallback = pipeline
			continue
		}
		route, compileErr := compileRoute(profileConf.Route, allowedLabels, pipeline)
		if compileErr != nil {
			return nil, fmt.Errorf("compile scheduler profile %q route: %w", name, compileErr)
		}
		set.routes = append(set.routes, route)
	}
	if !defaultSeen {
		legacy, compileErr := compileLegacy(ctx, cfg.Scheduler, registry, set)
		if compileErr != nil {
			return nil, fmt.Errorf("compile legacy scheduler profile: %w", compileErr)
		}
		set.fallback = legacy
	}
	return set, nil
}

func compileLegacy(ctx context.Context, scheduler *config.WrapperSchedulerConf, registry *plugin.Registry, set *Set) (*Pipeline, error) {
	pipeline := &Pipeline{
		Name: "default", TopN: scheduler.PrioritySelectNum, Selection: SelectionRandom,
		NoCandidate: NoCandidateBackoff,
	}
	if scheduler.Filter != nil {
		for _, name := range scheduler.Filter.EnableFilters {
			conf := config.SchedulerProfilePluginConf{Name: name, Type: plugin.TypeGo}
			selector, err := registry.BuildFilter(ctx, conf)
			if err != nil {
				// Legacy compatibility: pre-plugin configs silently skipped
				// unregistered filter names; keep tolerating stale entries
				// so an upgrade does not turn them startup-fatal.
				if errors.Is(err, plugin.ErrUnknownPlugin) {
					log.G(ctx).Warnf("legacy scheduler filter %q is not registered; skipping", name)
					continue
				}
				return nil, err
			}
			pipeline.Filters = append(pipeline.Filters, FilterPlugin{
				Name: name, Selector: selector, Failure: FilterFailClosed,
				Observer: pluginObserver(pipeline.Name, name, PluginKindFilter),
			})
			set.addCloser(selector)
		}
	}
	if scheduler.Score != nil && scheduler.Score.ResourceWeights != nil {
		for _, name := range scheduler.Score.EnableScorers {
			conf := config.SchedulerProfilePluginConf{Name: name, Type: plugin.TypeGo}
			selector, err := registry.BuildScore(ctx, conf)
			if err != nil {
				if errors.Is(err, plugin.ErrUnknownPlugin) {
					log.G(ctx).Warnf("legacy scheduler scorer %q is not registered; skipping", name)
					continue
				}
				return nil, err
			}
			weight := selector.Weight()
			if weight <= 0 || math.IsNaN(weight) || math.IsInf(weight, 0) {
				// Legacy compatibility: a zero weight meant score*0 (random
				// pick); skipping preserves that instead of failing every create.
				log.G(ctx).Warnf("legacy scheduler scorer %q has invalid weight %v; skipping", name, weight)
				continue
			}
			pipeline.Scores = append(pipeline.Scores, ScorePlugin{
				Name: name, Selector: selector, Weight: weight, Failure: ScoreSkip,
				Observer: pluginObserver(pipeline.Name, name, PluginKindScore),
			})
			set.addCloser(selector)
		}
	}
	if len(pipeline.Scores) == 0 {
		// A legacy pipeline with zero scorers has no scoring stage: selection
		// degrades to an approximate first-fit over enumeration order (with
		// priority_select_num=1 the first node always wins), producing extreme
		// stacking. This usually indicates a missing score config rather than
		// intent, so warn loudly.
		log.G(ctx).Warnf("legacy scheduler profile compiled with zero scorers; " +
			"selection degenerates to first-fit stacking (check scheduler.score config)")
	}
	return pipeline, nil
}

func compileProfile(ctx context.Context, sched *config.WrapperSchedulerConf, conf config.SchedulerProfileConf, registry *plugin.Registry, set *Set) (*Pipeline, error) {
	filterFailure, scoreFailure, noCandidate, err := failurePolicies(conf.Failure)
	if err != nil {
		return nil, err
	}
	topN := conf.Selection.TopN
	if topN == 0 {
		topN = 1
	}
	if topN < -1 {
		return nil, fmt.Errorf("selection.top_n must be -1 or positive, got %d", topN)
	}
	method := strings.ToLower(strings.TrimSpace(conf.Selection.Method))
	if method == "" {
		method = SelectionRandom
	}
	switch method {
	case SelectionRandom, SelectionSpread, SelectionHighest:
	default:
		return nil, fmt.Errorf("unknown selection.method %q", method)
	}
	pipeline := &Pipeline{
		Name: strings.TrimSpace(conf.Name), TopN: topN, Selection: method, NoCandidate: noCandidate,
	}
	for _, name := range mandatoryGuardNames {
		selector, buildErr := registry.BuildFilter(ctx, config.SchedulerProfilePluginConf{Name: name, Type: plugin.TypeGo})
		if buildErr != nil {
			return nil, fmt.Errorf("build mandatory guard %q: %w", name, buildErr)
		}
		pipeline.Guards = append(pipeline.Guards, FilterPlugin{
			Name: name, Selector: selector, Failure: FilterFailClosed,
			Observer: pluginObserver(pipeline.Name, name, PluginKindGuard),
		})
		set.addCloser(selector)
	}
	guardSet := make(map[string]struct{}, len(mandatoryGuardNames))
	for _, name := range mandatoryGuardNames {
		guardSet[name] = struct{}{}
	}
	seenFilters := make(map[string]struct{}, len(conf.Filters))
	for _, pluginConf := range conf.Filters {
		if !enabled(pluginConf.Enabled) {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(pluginConf.Name))
		if _, guard := guardSet[name]; guard {
			return nil, fmt.Errorf("mandatory guard %q must not be configured as an optional filter", name)
		}
		key := profilePluginKey(pluginConf)
		if _, duplicate := seenFilters[key]; duplicate {
			return nil, fmt.Errorf("duplicate filter plugin %q", key)
		}
		seenFilters[key] = struct{}{}
		selector, buildErr := registry.BuildFilter(ctx, pluginConf)
		if buildErr != nil {
			return nil, buildErr
		}
		pipeline.Filters = append(pipeline.Filters, FilterPlugin{
			Name: name, Selector: selector, Failure: filterFailure,
			Observer: pluginObserver(pipeline.Name, name, PluginKindFilter),
		})
		set.addCloser(selector)
	}
	seenScores := make(map[string]struct{}, len(conf.Scores))
	for _, pluginConf := range conf.Scores {
		if !enabled(pluginConf.Enabled) {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(pluginConf.Name))
		key := profilePluginKey(pluginConf)
		if _, duplicate := seenScores[key]; duplicate {
			return nil, fmt.Errorf("duplicate score plugin %q", key)
		}
		seenScores[key] = struct{}{}
		if err := validateLegacyCoupledScoreConf(sched, name, pluginConf); err != nil {
			return nil, err
		}
		selector, buildErr := registry.BuildScore(ctx, pluginConf)
		if buildErr != nil {
			return nil, buildErr
		}
		weight := pluginConf.Weight
		if weight == 0 {
			weight = selector.Weight()
		}
		if weight <= 0 || math.IsNaN(weight) || math.IsInf(weight, 0) {
			return nil, fmt.Errorf("score plugin %q has invalid weight %v: set a positive weight on the profile entry (legacy built-in scorers can also fall back to scheduler.score.plugin_conf.<name>.weight)", name, weight)
		}
		if pluginConf.DefaultScore < 0 || pluginConf.DefaultScore > 100 || math.IsNaN(pluginConf.DefaultScore) || math.IsInf(pluginConf.DefaultScore, 0) {
			return nil, fmt.Errorf("score plugin %q has invalid default_score %v", name, pluginConf.DefaultScore)
		}
		pipeline.Scores = append(pipeline.Scores, ScorePlugin{
			Name: name, Selector: selector, Weight: weight, Failure: scoreFailure,
			DefaultScore: pluginConf.DefaultScore, ForceEnabled: true,
			Observer: pluginObserver(pipeline.Name, name, PluginKindScore),
		})
		set.addCloser(selector)
	}
	return pipeline, nil
}

func failurePolicies(conf config.SchedulerFailureConf) (FilterFailurePolicy, ScoreFailurePolicy, NoCandidatePolicy, error) {
	filterPolicy := FilterFailurePolicy(strings.ToLower(strings.TrimSpace(conf.Filter)))
	if filterPolicy == "" {
		filterPolicy = FilterFailClosed
	}
	if filterPolicy != FilterFailClosed && filterPolicy != FilterFailOpen {
		return "", "", "", fmt.Errorf("unknown failure.filter policy %q", conf.Filter)
	}
	scorePolicy := ScoreFailurePolicy(strings.ToLower(strings.TrimSpace(conf.Score)))
	if scorePolicy == "" {
		scorePolicy = ScoreDefaultScore
	}
	if scorePolicy != ScoreDefaultScore && scorePolicy != ScoreFailClosed {
		return "", "", "", fmt.Errorf("unknown failure.score policy %q", conf.Score)
	}
	noCandidate := NoCandidatePolicy(strings.ToLower(strings.TrimSpace(conf.NoCandidate)))
	if noCandidate == "" {
		noCandidate = NoCandidateFail
	}
	if noCandidate != NoCandidateFail && noCandidate != NoCandidateBackoff {
		return "", "", "", fmt.Errorf("unknown failure.no_candidate policy %q", conf.NoCandidate)
	}
	return filterPolicy, scorePolicy, noCandidate, nil
}

func enabled(value *bool) bool { return value == nil || *value }

// validateLegacyCoupledScoreConf rejects profile entries that reference the
// built-in scorers still reading their factor switches from the legacy global
// scheduler.score tree when that tree is missing the required block, disables
// the scorer, or leaves every enabled factor with a zero resource weight —
// without these checks such a scorer silently contributes nothing. Profiles
// injected from scheduler_factory.yaml always carry the legacy score subtree,
// so the error only fires for hand-written profiles that forgot the coupling.
func validateLegacyCoupledScoreConf(sched *config.WrapperSchedulerConf, name string, conf config.SchedulerProfilePluginConf) error {
	kind := strings.ToLower(strings.TrimSpace(conf.Type))
	if kind == "" || kind == "builtin" {
		kind = plugin.TypeGo
	}
	if kind != plugin.TypeGo {
		return nil
	}
	missing := func(block string) error {
		return fmt.Errorf("score plugin %q requires the legacy %s block: this built-in scorer reads its factor switches from the legacy scheduler.score tree (copy it from scheduler_factory.yaml or set scheduler.score accordingly); without it the scorer would silently score nothing", name, block)
	}
	var factors []string
	var disabled bool
	switch name {
	case "real_time_weighted_average":
		if sched == nil || sched.Score == nil || sched.Score.ScorePluginConf.RealTimeWeightedAverage == nil {
			return missing("scheduler.score.plugin_conf.real_time_weighted_average")
		}
		factors = sched.Score.ScorePluginConf.RealTimeWeightedAverage.EnableWeightFactors
		disabled = sched.Score.ScorePluginConf.RealTimeWeightedAverage.Disable
	case "image_score":
		if sched == nil || sched.Score == nil || sched.Score.ScorePluginConf.ImageScore == nil {
			return missing("scheduler.score.plugin_conf.image_score")
		}
		factors = sched.Score.ScorePluginConf.ImageScore.EnableWeightFactors
		disabled = sched.Score.ScorePluginConf.ImageScore.Disable
	case "multi_factor_weighted_average":
		if sched == nil || sched.Score == nil || sched.Score.ScorePluginConf.MultiFactorWeightedAverage == nil {
			return missing("scheduler.score.plugin_conf.multi_factor_weighted_average")
		}
		factors = sched.Score.ScorePluginConf.MultiFactorWeightedAverage.EnableWeightFactors
		disabled = sched.Score.ScorePluginConf.MultiFactorWeightedAverage.Disable
	default:
		return nil
	}
	if disabled {
		return fmt.Errorf("score plugin %q is disabled via scheduler.score.plugin_conf.%[1]s.disable: true but referenced by a profile: "+
			"profile scorers are ForceEnabled and the disable flag is ignored at runtime, so the scorer would silently score nothing; "+
			"remove the disable flag or drop the plugin from the profile", name)
	}
	if sched.Score.ResourceWeights == nil {
		return missing("scheduler.score.resource_weights")
	}
	totalWeight := 0.0
	for _, factor := range factors {
		totalWeight += sched.Score.ResourceWeights[factor]
	}
	if totalWeight == 0 {
		return fmt.Errorf("score plugin %q has no enabled factor with a non-zero scheduler.score.resource_weights entry: "+
			"the scorer would silently score nothing; enable at least one factor in scheduler.score.plugin_conf.%[1]s.enable_weight_factors "+
			"and give it a positive resource weight", name)
	}
	return nil
}

func profilePluginKey(conf config.SchedulerProfilePluginConf) string {
	kind := strings.ToLower(strings.TrimSpace(conf.Type))
	if kind == "" || kind == "builtin" {
		kind = plugin.TypeGo
	}
	return kind + "/" + strings.ToLower(strings.TrimSpace(conf.Name))
}

func compileRoute(conf config.SchedulerProfileRouteConf, allowedLabels map[string]struct{}, pipeline *Pipeline) (compiledRoute, error) {
	if len(conf.InstanceTypes) == 0 && len(conf.Labels) == 0 {
		return compiledRoute{}, errors.New("non-default profile route is empty")
	}
	route := compiledRoute{labels: make(map[string]string, len(conf.Labels)), pipeline: pipeline}
	for _, expression := range conf.InstanceTypes {
		expression = strings.TrimSpace(expression)
		if expression == "" {
			return compiledRoute{}, errors.New("route.instance_types contains an empty expression")
		}
		pattern, err := regexp.Compile("^(?:" + expression + ")$")
		if err != nil {
			return compiledRoute{}, fmt.Errorf("invalid instance type expression %q: %w", expression, err)
		}
		route.instanceTypes = append(route.instanceTypes, pattern)
	}
	for key, value := range conf.Labels {
		if _, allowed := allowedLabels[key]; !allowed {
			return compiledRoute{}, fmt.Errorf("route label %q is not in profile_route_label_keys", key)
		}
		route.labels[key] = value
	}
	return route, nil
}

func (r compiledRoute) matches(selection *selctx.SelectorCtx) bool {
	if len(r.instanceTypes) > 0 {
		matched := false
		for _, pattern := range r.instanceTypes {
			if pattern.MatchString(selection.InstanceType) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for key, expected := range r.labels {
		if selection.RequestLabels[key] != expected {
			return false
		}
	}
	return true
}

func (s *Set) Match(selection *selctx.SelectorCtx) *Pipeline {
	if s == nil {
		return nil
	}
	for _, route := range s.routes {
		if route.matches(selection) {
			return route.pipeline
		}
	}
	return s.fallback
}

// Acquire pins one immutable Profile set for the lifetime of a scheduling
// request. Once a set is retired by hot reload it rejects new leases, while
// existing requests may finish before external plugin connections are closed.
func (s *Set) Acquire(selection *selctx.SelectorCtx) (*Pipeline, func(), bool) {
	if s == nil {
		return nil, nil, false
	}
	s.lifecycleMu.Lock()
	if s.retired {
		s.lifecycleMu.Unlock()
		return nil, nil, false
	}
	s.references++
	s.lifecycleMu.Unlock()

	var once sync.Once
	release := func() { once.Do(s.release) }
	return s.Match(selection), release, true
}

func (s *Set) release() {
	s.lifecycleMu.Lock()
	if s.references > 0 {
		s.references--
	}
	closeNow := s.retired && s.references == 0
	s.lifecycleMu.Unlock()
	if closeNow {
		_ = s.closePlugins()
	}
}

func (s *Set) Names() []string {
	if s == nil {
		return nil
	}
	names := make([]string, 0, len(s.routes)+1)
	for _, route := range s.routes {
		names = append(names, route.pipeline.Name)
	}
	if s.fallback != nil {
		names = append(names, s.fallback.Name)
	}
	sort.Strings(names)
	return names
}

func (s *Set) addCloser(value any) {
	if closer, ok := value.(io.Closer); ok {
		s.closers = append(s.closers, closer)
	}
}

func (s *Set) Close() error {
	if s == nil {
		return nil
	}
	s.lifecycleMu.Lock()
	s.retired = true
	closeNow := s.references == 0
	s.lifecycleMu.Unlock()
	if !closeNow {
		return nil
	}
	return s.closePlugins()
}

func (s *Set) closePlugins() error {
	var result error
	s.closeOnce.Do(func() {
		for _, closer := range s.closers {
			if err := closer.Close(); err != nil {
				result = errors.Join(result, err)
			}
		}
	})
	return result
}
