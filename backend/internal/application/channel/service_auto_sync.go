package channel

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"time"

	domainchannel "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/channel"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
	"go.uber.org/zap"
)

const (
	autoSyncStartupDelay       = 15 * time.Second
	autoSyncTickInterval       = time.Minute
	autoSyncDefaultInterval    = 5 * time.Minute
	autoSyncMaxBackoff         = time.Hour
	autoSyncPerUpstreamTimeout = 30 * time.Second
	autoSyncMaxConcurrency     = 3
)

type autoSyncUpstreamState struct {
	lastFingerprint     string
	nextRunAt           time.Time
	consecutiveFailures int
	inFlight            bool
}

func (s *Service) ensureAutoSyncWakeCh() chan struct{} {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if s.autoSyncWakeCh == nil {
		s.autoSyncWakeCh = make(chan struct{}, 1)
	}
	return s.autoSyncWakeCh
}

func (s *Service) resetAutoSyncState(upstreamID uint) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if s.autoSyncStates == nil {
		s.autoSyncStates = make(map[uint]*autoSyncUpstreamState)
	}
	if state, ok := s.autoSyncStates[upstreamID]; ok {
		state.lastFingerprint = ""
		state.nextRunAt = time.Time{}
		state.consecutiveFailures = 0
		return
	}
	s.autoSyncStates[upstreamID] = &autoSyncUpstreamState{}
}

func (s *Service) invalidateAutoSyncFingerprint(upstreamID uint) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if state, ok := s.autoSyncStates[upstreamID]; ok {
		state.lastFingerprint = ""
	}
}

func (s *Service) clearAutoSyncState(upstreamID uint) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if state, ok := s.autoSyncStates[upstreamID]; ok && !state.inFlight {
		delete(s.autoSyncStates, upstreamID)
	}
}

func (s *Service) triggerAutoSyncUpstream(upstreamID uint) {
	s.autoSyncMu.Lock()
	if s.autoSyncStates == nil {
		s.autoSyncStates = make(map[uint]*autoSyncUpstreamState)
	}
	state, ok := s.autoSyncStates[upstreamID]
	if !ok {
		state = &autoSyncUpstreamState{}
		s.autoSyncStates[upstreamID] = state
	}
	state.nextRunAt = time.Time{}
	if s.autoSyncWakeCh == nil {
		s.autoSyncWakeCh = make(chan struct{}, 1)
	}
	wakeCh := s.autoSyncWakeCh
	s.autoSyncMu.Unlock()

	select {
	case wakeCh <- struct{}{}:
	default:
	}
}

// StartAutoSyncWorker 启动单个轻量后台协程，定期镜像已开启自动同步的上游模型目录。
func (s *Service) StartAutoSyncWorker(ctx context.Context) {
	if ctx == nil || s.repo == nil || s.llmClient == nil {
		return
	}
	wakeCh := s.ensureAutoSyncWakeCh()
	go func() {
		startupTimer := time.NewTimer(autoSyncStartupDelay)
		select {
		case <-ctx.Done():
			startupTimer.Stop()
			return
		case <-wakeCh:
			startupTimer.Stop()
		case <-startupTimer.C:
		}

		s.runAutoSyncCycle(ctx)

		ticker := time.NewTicker(autoSyncTickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wakeCh:
				s.runAutoSyncCycle(ctx)
			case <-ticker.C:
				s.runAutoSyncCycle(ctx)
			}
		}
	}()
}

func (s *Service) runAutoSyncCycle(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	upstreams, err := s.repo.ListAutoSyncUpstreams(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.warn("auto_sync_list_upstreams_failed", zap.Error(err))
		}
		return
	}

	now := time.Now()
	due := s.selectDueAutoSyncUpstreams(upstreams, now)
	if len(due) == 0 {
		return
	}

	sem := make(chan struct{}, autoSyncMaxConcurrency)
	var wg sync.WaitGroup
	for _, up := range due {
		upstream := up
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.finishAutoSyncInFlight(upstream.ID)
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			s.syncAutoUpstream(ctx, upstream)
		}()
	}
	wg.Wait()
}

func (s *Service) selectDueAutoSyncUpstreams(upstreams []domainchannel.Upstream, now time.Time) []domainchannel.Upstream {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()

	if len(upstreams) == 0 {
		for id, state := range s.autoSyncStates {
			if !state.inFlight {
				delete(s.autoSyncStates, id)
			}
		}
		return nil
	}

	if s.autoSyncStates == nil {
		s.autoSyncStates = make(map[uint]*autoSyncUpstreamState, len(upstreams))
	}

	activeIDs := make(map[uint]struct{}, len(upstreams))
	due := make([]domainchannel.Upstream, 0, len(upstreams))
	for _, up := range upstreams {
		activeIDs[up.ID] = struct{}{}
		state, ok := s.autoSyncStates[up.ID]
		if !ok {
			state = &autoSyncUpstreamState{}
			s.autoSyncStates[up.ID] = state
		}
		if state.inFlight {
			continue
		}
		if state.nextRunAt.IsZero() || !now.Before(state.nextRunAt) {
			state.inFlight = true
			due = append(due, up)
		}
	}

	for id, state := range s.autoSyncStates {
		if _, ok := activeIDs[id]; !ok && !state.inFlight {
			delete(s.autoSyncStates, id)
		}
	}
	return due
}

func (s *Service) finishAutoSyncInFlight(upstreamID uint) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if state, ok := s.autoSyncStates[upstreamID]; ok {
		state.inFlight = false
	}
}

func (s *Service) getAutoSyncFingerprint(upstreamID uint) string {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if state, ok := s.autoSyncStates[upstreamID]; ok {
		return state.lastFingerprint
	}
	return ""
}

func (s *Service) recordAutoSyncSuccess(upstreamID uint, fingerprint string) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if s.autoSyncStates == nil {
		s.autoSyncStates = make(map[uint]*autoSyncUpstreamState)
	}
	state, ok := s.autoSyncStates[upstreamID]
	if !ok {
		state = &autoSyncUpstreamState{}
		s.autoSyncStates[upstreamID] = state
	}
	state.lastFingerprint = fingerprint
	state.consecutiveFailures = 0
	state.nextRunAt = time.Now().Add(autoSyncDefaultInterval)
}

func (s *Service) recordAutoSyncSkipped(upstreamID uint) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if state, ok := s.autoSyncStates[upstreamID]; ok {
		state.nextRunAt = time.Now().Add(autoSyncDefaultInterval)
	}
}

func (s *Service) recordAutoSyncFailure(upstreamID uint, err error) {
	s.autoSyncMu.Lock()
	if s.autoSyncStates == nil {
		s.autoSyncStates = make(map[uint]*autoSyncUpstreamState)
	}
	state, ok := s.autoSyncStates[upstreamID]
	if !ok {
		state = &autoSyncUpstreamState{}
		s.autoSyncStates[upstreamID] = state
	}
	state.consecutiveFailures++
	backoff := autoSyncBackoff(state.consecutiveFailures)
	state.nextRunAt = time.Now().Add(backoff)
	failures := state.consecutiveFailures
	s.autoSyncMu.Unlock()

	s.warn("auto_sync_upstream_failed",
		zap.Uint("upstream_id", upstreamID),
		zap.Int("consecutive_failures", failures),
		zap.Duration("next_retry_in", backoff),
		zap.Error(err),
	)
}

func autoSyncBackoff(consecutiveFailures int) time.Duration {
	if consecutiveFailures <= 1 {
		return autoSyncDefaultInterval
	}
	backoff := autoSyncDefaultInterval
	for i := 1; i < consecutiveFailures; i++ {
		backoff *= 2
		if backoff >= autoSyncMaxBackoff {
			return autoSyncMaxBackoff
		}
	}
	return backoff
}

func autoSyncFingerprint(items []llm.ModelItem, compatible string, protocolDefaultsJSON string) string {
	snapshotID := remoteModelsSnapshotID(items)
	sum := sha256.Sum256([]byte(
		snapshotID + "|" + strings.TrimSpace(compatible) + "|" + strings.TrimSpace(protocolDefaultsJSON),
	))
	return fmt.Sprintf("%x", sum)
}

func (s *Service) syncAutoUpstream(ctx context.Context, up domainchannel.Upstream) {
	if ctx.Err() != nil {
		return
	}
	if s.cache != nil && s.loadBreakerDefaults(ctx).Enabled {
		if open, _ := s.cache.QueryUpstreamCircuitStatus(ctx, up.ID); open {
			s.recordAutoSyncSkipped(up.ID)
			return
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, autoSyncPerUpstreamTimeout)
	defer cancel()

	items, err := s.fetchRemoteModels(runCtx, &up)
	if err != nil {
		if ctx.Err() == nil {
			s.recordAutoSyncFailure(up.ID, err)
		}
		return
	}
	items = normalizeRemoteModelItems(items)
	if len(items) == 0 {
		s.warn("auto_sync_empty_remote_models_skipped",
			zap.Uint("upstream_id", up.ID),
			zap.String("upstream_name", up.Name),
		)
		s.recordAutoSyncSkipped(up.ID)
		return
	}

	// 快速路径：远端快照与上游协议配置未变化时直接跳过，避免任何数据库写入与缓存失效。
	fingerprint := autoSyncFingerprint(items, up.Compatible, up.ProtocolDefaultsJSON)
	if fingerprint == s.getAutoSyncFingerprint(up.ID) {
		s.recordAutoSyncSuccess(up.ID, fingerprint)
		return
	}

	syncResult, err := s.reconcileRemoteModelSnapshot(runCtx, &up, items, false)
	if err != nil {
		if ctx.Err() == nil {
			s.recordAutoSyncFailure(up.ID, err)
		}
		return
	}

	remoteNames := make([]string, 0, len(items))
	for _, item := range items {
		remoteNames = append(remoteNames, item.ID)
	}
	rows, err := s.repo.ListUpstreamModelsByNames(runCtx, up.ID, remoteNames)
	if err != nil {
		if ctx.Err() == nil {
			s.recordAutoSyncFailure(up.ID, err)
		}
		return
	}
	boundNames := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.PlatformModelName) != "" {
			boundNames[strings.TrimSpace(row.UpstreamModelName)] = struct{}{}
		}
	}

	importItems := make([]ImportUpstreamModelItemInput, 0)
	for _, item := range items {
		name := strings.TrimSpace(item.ID)
		if name == "" {
			continue
		}
		if _, bound := boundNames[name]; bound {
			continue
		}
		kindsJSON := inferKindsJSON(name)
		protocols, protoErr := suggestSyncProtocols(up.Compatible, up.ProtocolDefaultsJSON, kindsJSON)
		if protoErr != nil || len(protocols) == 0 {
			continue
		}
		importItems = append(importItems, ImportUpstreamModelItemInput{
			PlatformModelName: name,
			UpstreamModelName: name,
			Protocols:         protocols,
			KindsJSON:         kindsJSON,
			Status:            "active",
		})
	}

	importedCount := 0
	if len(importItems) > 0 {
		var defaultGroupIDs []uint
		if s.permGroupRepo != nil {
			if ids, groupErr := s.permGroupRepo.ListDefaultGroupIDs(runCtx); groupErr == nil {
				defaultGroupIDs = ids
			}
		}
		importResult, importErr := s.ImportUpstreamModels(runCtx, up.ID, ImportUpstreamModelsInput{
			Items:              importItems,
			PermissionGroupIDs: defaultGroupIDs,
		})
		if importErr != nil {
			if ctx.Err() == nil {
				s.recordAutoSyncFailure(up.ID, importErr)
			}
			return
		}
		importedCount = importResult.ImportedCount
	}

	s.recordAutoSyncSuccess(up.ID, fingerprint)

	if s.logger != nil && (syncResult.CreatedUpstreamModels > 0 ||
		syncResult.UpdatedUpstreamModels > 0 ||
		syncResult.ReactivatedModels > 0 ||
		syncResult.InactivatedModels > 0 ||
		importedCount > 0) {
		s.logger.Info("auto_sync_upstream_completed",
			zap.Uint("upstream_id", up.ID),
			zap.String("upstream_name", up.Name),
			zap.Int("created", syncResult.CreatedUpstreamModels),
			zap.Int("updated", syncResult.UpdatedUpstreamModels),
			zap.Int("reactivated", syncResult.ReactivatedModels),
			zap.Int64("inactivated", syncResult.InactivatedModels),
			zap.Int("imported", importedCount),
		)
	}
}
