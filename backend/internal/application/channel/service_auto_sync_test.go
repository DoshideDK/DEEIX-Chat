package channel

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/config"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/models"
	channelrepo "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/postgres/channel"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/ports/llm"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type stubAutoSyncLLMGateway struct {
	mu    sync.Mutex
	items []llm.ModelItem
	err   error
	calls int
}

func (g *stubAutoSyncLLMGateway) Generate(context.Context, llm.RouteConfig, llm.GenerateInput) (*llm.GenerateOutput, error) {
	return nil, errors.New("not implemented")
}

func (g *stubAutoSyncLLMGateway) ListModels(context.Context, llm.RouteConfig) ([]llm.ModelItem, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	if g.err != nil {
		return nil, g.err
	}
	copied := make([]llm.ModelItem, len(g.items))
	copy(copied, g.items)
	return copied, nil
}

func (g *stubAutoSyncLLMGateway) setResult(items []llm.ModelItem, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.items = items
	g.err = err
}

func openAutoSyncTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "auto-sync.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(
		&models.LLMUpstream{},
		&models.LLMUpstreamModel{},
		&models.LLMPlatformModel{},
		&models.LLMPlatformModelRoute{},
		&models.LLMModelVendor{},
		&models.LLMModelDisplayGroup{},
		&models.PermissionGroup{},
		&models.PermissionGroupModelAccess{},
		&models.PermissionGroupModelRule{},
	); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	if err := db.Create(&models.LLMModelVendor{Key: "openai", Name: "OpenAI", Icon: "openai", BuiltIn: true}).Error; err != nil {
		t.Fatalf("seed openai vendor: %v", err)
	}
	return db
}

func TestAutoSyncMirrorsAndSkipsUnchangedSnapshot(t *testing.T) {
	db := openAutoSyncTestDB(t)
	ctx := context.Background()
	const encryptionKey = "test-data-encryption-key-32-bytes"

	defaultGroup := models.PermissionGroup{Name: "Default", IsDefault: true}
	if err := db.Create(&defaultGroup).Error; err != nil {
		t.Fatalf("create default group: %v", err)
	}

	gateway := &stubAutoSyncLLMGateway{
		items: []llm.ModelItem{
			{ID: "gpt-4o", OwnedBy: "openai"},
			{ID: "gpt-4.1", OwnedBy: "openai"},
		},
	}
	repo := channelrepo.NewRepo(db)
	service := NewServiceWithRuntime(
		config.NewRuntime(config.Config{DataEncryptionKey: encryptionKey}),
		repo,
		repo,
		nil,
		gateway,
	)
	service.permGroupRepo = repo

	created, err := service.CreateUpstream(ctx, CreateUpstreamInput{
		Name:       "mirror-upstream",
		BaseURL:    "https://api.example.com/v1",
		Compatible: "openai",
		APIKeys:    `{"strategy":"failover","keys":[{"key":"sk-test-123456","status":"active"}]}`,
		Status:     "active",
		AutoSync:   true,
	})
	if err != nil {
		t.Fatalf("CreateUpstream() error = %v", err)
	}
	if !created.AutoSync {
		t.Fatalf("expected created upstream AutoSync = true")
	}

	// 首次同步：应同步目录并镜像创建平台模型和路由绑定。
	service.runAutoSyncCycle(ctx)

	var upstreamModels []models.LLMUpstreamModel
	if err := db.Where("upstream_id = ?", created.ID).Order("upstream_model_name ASC").Find(&upstreamModels).Error; err != nil {
		t.Fatalf("query upstream models: %v", err)
	}
	if len(upstreamModels) != 2 {
		t.Fatalf("expected 2 upstream models, got %d", len(upstreamModels))
	}

	var platformModels []models.LLMPlatformModel
	if err := db.Order("name ASC").Find(&platformModels).Error; err != nil {
		t.Fatalf("query platform models: %v", err)
	}
	if len(platformModels) != 2 || platformModels[0].Name != "gpt-4.1" || platformModels[1].Name != "gpt-4o" {
		t.Fatalf("unexpected platform models: %+v", platformModels)
	}

	var routeCount int64
	if err := db.Model(&models.LLMPlatformModelRoute{}).Count(&routeCount).Error; err != nil {
		t.Fatalf("count routes: %v", err)
	}
	if routeCount < 2 {
		t.Fatalf("expected at least 2 mirrored routes, got %d", routeCount)
	}

	// 记录上次同步后的时间戳，强制触发第二次同步（远端模型未变化）。
	firstUpdatedAt := upstreamModels[0].UpdatedAt
	service.autoSyncMu.Lock()
	service.autoSyncStates[created.ID].nextRunAt = time.Now().Add(-time.Second)
	service.autoSyncMu.Unlock()

	time.Sleep(15 * time.Millisecond)
	service.runAutoSyncCycle(ctx)

	var afterSkip models.LLMUpstreamModel
	if err := db.First(&afterSkip, upstreamModels[0].ID).Error; err != nil {
		t.Fatalf("reload upstream model: %v", err)
	}
	if !afterSkip.UpdatedAt.Equal(firstUpdatedAt) {
		t.Fatalf("expected unchanged snapshot to skip DB write, updatedAt changed from %v to %v", firstUpdatedAt, afterSkip.UpdatedAt)
	}

	// 远端移除 gpt-4o，新增 gpt-4.1-mini：旧模型停用，新模型自动镜像绑定。
	gateway.setResult([]llm.ModelItem{
		{ID: "gpt-4.1", OwnedBy: "openai"},
		{ID: "gpt-4.1-mini", OwnedBy: "openai"},
	}, nil)
	service.autoSyncMu.Lock()
	service.autoSyncStates[created.ID].nextRunAt = time.Now().Add(-time.Second)
	service.autoSyncMu.Unlock()

	service.runAutoSyncCycle(ctx)

	var removedModel models.LLMUpstreamModel
	if err := db.Where("upstream_id = ? AND upstream_model_name = ?", created.ID, "gpt-4o").First(&removedModel).Error; err != nil {
		t.Fatalf("query removed model: %v", err)
	}
	if removedModel.Status != "inactive" {
		t.Fatalf("expected removed model status = inactive, got %q", removedModel.Status)
	}

	var addedPlatform models.LLMPlatformModel
	if err := db.Where("name = ?", "gpt-4.1-mini").First(&addedPlatform).Error; err != nil {
		t.Fatalf("expected new model gpt-4.1-mini mirrored to platform models: %v", err)
	}

	// 远端返回空列表：自动同步应跳过，不应停用已有模型。
	gateway.setResult([]llm.ModelItem{}, nil)
	service.autoSyncMu.Lock()
	service.autoSyncStates[created.ID].nextRunAt = time.Now().Add(-time.Second)
	service.autoSyncMu.Unlock()

	service.runAutoSyncCycle(ctx)

	var keptModel models.LLMUpstreamModel
	if err := db.Where("upstream_id = ? AND upstream_model_name = ?", created.ID, "gpt-4.1").First(&keptModel).Error; err != nil {
		t.Fatalf("query kept model: %v", err)
	}
	if keptModel.Status != "active" {
		t.Fatalf("expected empty remote list not to inactivate existing model, got %q", keptModel.Status)
	}
}

func TestAutoSyncBackoffCapsAtMax(t *testing.T) {
	if got := autoSyncBackoff(1); got != 5*time.Minute {
		t.Fatalf("backoff(1) = %v, want 5m", got)
	}
	if got := autoSyncBackoff(2); got != 10*time.Minute {
		t.Fatalf("backoff(2) = %v, want 10m", got)
	}
	if got := autoSyncBackoff(3); got != 20*time.Minute {
		t.Fatalf("backoff(3) = %v, want 20m", got)
	}
	if got := autoSyncBackoff(10); got != time.Hour {
		t.Fatalf("backoff(10) = %v, want 1h", got)
	}
}
