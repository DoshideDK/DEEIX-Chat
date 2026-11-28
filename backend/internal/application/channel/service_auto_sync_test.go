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

func TestAutoSyncBeforeModelSelectorMirrorsAndSkipsUnchangedSnapshot(t *testing.T) {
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

	// 打开模型选择器（ListActiveModels）：自动同步并直接返回镜像后的最新模型列表。
	activeModels, err := service.ListActiveModels(ctx, 0)
	if err != nil {
		t.Fatalf("ListActiveModels() error = %v", err)
	}
	if len(activeModels) != 2 {
		t.Fatalf("expected 2 active models from selector, got %d", len(activeModels))
	}

	var upstreamModels []models.LLMUpstreamModel
	if err := db.Where("upstream_id = ?", created.ID).Order("upstream_model_name ASC").Find(&upstreamModels).Error; err != nil {
		t.Fatalf("query upstream models: %v", err)
	}
	if len(upstreamModels) != 2 {
		t.Fatalf("expected 2 upstream models, got %d", len(upstreamModels))
	}

	// 再次打开模型选择器（远端模型未变化）：指纹一致，跳过数据库写入。
	firstUpdatedAt := upstreamModels[0].UpdatedAt
	time.Sleep(15 * time.Millisecond)
	if _, err := service.ListActiveModels(ctx, 0); err != nil {
		t.Fatalf("second ListActiveModels() error = %v", err)
	}

	var afterSkip models.LLMUpstreamModel
	if err := db.First(&afterSkip, upstreamModels[0].ID).Error; err != nil {
		t.Fatalf("reload upstream model: %v", err)
	}
	if !afterSkip.UpdatedAt.Equal(firstUpdatedAt) {
		t.Fatalf("expected unchanged snapshot to skip DB write, updatedAt changed from %v to %v", firstUpdatedAt, afterSkip.UpdatedAt)
	}

	// 远端移除 gpt-4o，新增 gpt-4.1-mini：再次打开模型选择器自动停用旧模型、镜像新增模型并即时生效。
	gateway.setResult([]llm.ModelItem{
		{ID: "gpt-4.1", OwnedBy: "openai"},
		{ID: "gpt-4.1-mini", OwnedBy: "openai"},
	}, nil)

	activeModels, err = service.ListActiveModels(ctx, 0)
	if err != nil {
		t.Fatalf("ListActiveModels() after remote change error = %v", err)
	}
	if len(activeModels) != 2 {
		t.Fatalf("expected 2 active models after mirror update, got %d", len(activeModels))
	}
	names := map[string]bool{}
	for _, m := range activeModels {
		names[m.PlatformModelName] = true
	}
	if !names["gpt-4.1"] || !names["gpt-4.1-mini"] || names["gpt-4o"] {
		t.Fatalf("expected selector models {gpt-4.1, gpt-4.1-mini}, got %v", names)
	}

	var removedModel models.LLMUpstreamModel
	if err := db.Where("upstream_id = ? AND upstream_model_name = ?", created.ID, "gpt-4o").First(&removedModel).Error; err != nil {
		t.Fatalf("query removed model: %v", err)
	}
	if removedModel.Status != "inactive" {
		t.Fatalf("expected removed model status = inactive, got %q", removedModel.Status)
	}

	// 远端临时返回空列表：跳过，不应停用已有模型。
	gateway.setResult([]llm.ModelItem{}, nil)
	if _, err := service.ListActiveModels(ctx, 0); err != nil {
		t.Fatalf("ListActiveModels() on empty remote error = %v", err)
	}
	var keptModel models.LLMUpstreamModel
	if err := db.Where("upstream_id = ? AND upstream_model_name = ?", created.ID, "gpt-4.1").First(&keptModel).Error; err != nil {
		t.Fatalf("query kept model: %v", err)
	}
	if keptModel.Status != "active" {
		t.Fatalf("expected empty remote list not to inactivate existing model, got %q", keptModel.Status)
	}
}
