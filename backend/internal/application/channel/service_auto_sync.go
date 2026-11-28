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
	autoSyncPerUpstreamTimeout = 8 * time.Second
	autoSyncMaxConcurrency     = 4
)

func (s *Service) invalidateAutoSyncFingerprint(upstreamID uint) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	delete(s.autoSyncFingerprints, upstreamID)
}

func (s *Service) getAutoSyncFingerprint(upstreamID uint) string {
	s.autoSyncMu.RLock()
	defer s.autoSyncMu.RUnlock()
	return s.autoSyncFingerprints[upstreamID]
}

func (s *Service) setAutoSyncFingerprint(upstreamID uint, fingerprint string) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	if s.autoSyncFingerprints == nil {
		s.autoSyncFingerprints = make(map[uint]string)
	}
	s.autoSyncFingerprints[upstreamID] = fingerprint
}

func (s *Service) pruneAutoSyncFingerprints(activeIDs map[uint]struct{}) {
	s.autoSyncMu.Lock()
	defer s.autoSyncMu.Unlock()
	for id := range s.autoSyncFingerprints {
		if _, ok := activeIDs[id]; !ok {
			delete(s.autoSyncFingerprints, id)
		}
	}
}

func autoSyncFingerprint(items []llm.ModelItem, compatible string, protocolDefaultsJSON string) string {
	snapshotID := remoteModelsSnapshotID(items)
	sum := sha256.Sum256([]byte(
		snapshotID + "|" + strings.TrimSpace(compatible) + "|" + strings.TrimSpace(protocolDefaultsJSON),
	))
	return fmt.Sprintf("%x", sum)
}

// SyncAutoSyncUpstreams 在加载模型选择器前按需同步所有勾选了「自动同步」的活跃渠道。
// 多个并发请求通过 singleflight 合并为一次执行；单个渠道失败或超时不影响模型列表返回。
func (s *Service) SyncAutoSyncUpstreams(ctx context.Context) {
	if ctx == nil || ctx.Err() != nil || s.repo == nil || s.llmClient == nil {
		return
	}

	resultCh := s.autoSyncRequests.DoChan("auto_sync_all", func() (any, error) {
		syncCtx := context.WithoutCancel(ctx)
		s.syncAllAutoSyncUpstreams(syncCtx)
		return struct{}{}, nil
	})

	select {
	case <-ctx.Done():
	case <-resultCh:
	}
}

func (s *Service) syncAllAutoSyncUpstreams(ctx context.Context) {
	upstreams, err := s.repo.ListAutoSyncUpstreams(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.warn("auto_sync_list_upstreams_failed", zap.Error(err))
		}
		return
	}

	activeIDs := make(map[uint]struct{}, len(upstreams))
	for _, up := range upstreams {
		activeIDs[up.ID] = struct{}{}
	}
	s.pruneAutoSyncFingerprints(activeIDs)

	if len(upstreams) == 0 {
		return
	}

	sem := make(chan struct{}, autoSyncMaxConcurrency)
	var wg sync.WaitGroup
	for _, up := range upstreams {
		upstream := up
		wg.Add(1)
		go func() {
			defer wg.Done()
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

func (s *Service) syncAutoUpstream(ctx context.Context, up domainchannel.Upstream) {
	if ctx.Err() != nil {
		return
	}
	if s.cache != nil && s.loadBreakerDefaults(ctx).Enabled {
		if open, _ := s.cache.QueryUpstreamCircuitStatus(ctx, up.ID); open {
			return
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, autoSyncPerUpstreamTimeout)
	defer cancel()

	items, err := s.fetchRemoteModels(runCtx, &up)
	if err != nil {
		if ctx.Err() == nil {
			s.warn("auto_sync_upstream_failed",
				zap.Uint("upstream_id", up.ID),
				zap.String("upstream_name", up.Name),
				zap.Error(err),
			)
		}
		return
	}
	items = normalizeRemoteModelItems(items)
	if len(items) == 0 {
		s.warn("auto_sync_empty_remote_models_skipped",
			zap.Uint("upstream_id", up.ID),
			zap.String("upstream_name", up.Name),
		)
		return
	}

	// 快速路径：远端快照与上游协议配置未变化时直接跳过，避免任何数据库写入与缓存失效。
	fingerprint := autoSyncFingerprint(items, up.Compatible, up.ProtocolDefaultsJSON)
	if fingerprint == s.getAutoSyncFingerprint(up.ID) {
		return
	}

	// 自动应用远端目录变更（含停用已消失模型，等价于确认「应用同步」）。
	syncResult, err := s.reconcileRemoteModelSnapshot(runCtx, &up, items, false)
	if err != nil {
		if ctx.Err() == nil {
			s.warn("auto_sync_reconcile_failed",
				zap.Uint("upstream_id", up.ID),
				zap.String("upstream_name", up.Name),
				zap.Error(err),
			)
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
			s.warn("auto_sync_list_models_failed",
				zap.Uint("upstream_id", up.ID),
				zap.String("upstream_name", up.Name),
				zap.Error(err),
			)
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
				s.warn("auto_sync_import_failed",
					zap.Uint("upstream_id", up.ID),
					zap.String("upstream_name", up.Name),
					zap.Error(importErr),
				)
			}
			return
		}
		importedCount = importResult.ImportedCount
	}

	s.setAutoSyncFingerprint(up.ID, fingerprint)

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
