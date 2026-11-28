package conversation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/models"
)

func TestParseConversationSearchQuerySyntaxAndFallback(t *testing.T) {
	t.Run("space separated AND and hyphenated token", func(t *testing.T) {
		parsed := parseConversationSearchQuery("gpt-4o docker nginx")
		if parsed == nil || parsed.root == nil {
			t.Fatalf("expected parsed query")
		}
		if parsed.root.kind != nodeAnd || len(parsed.root.children) != 3 {
			t.Fatalf("root = %#v, want 3 AND terms", parsed.root)
		}
		if parsed.root.children[0].text != "gpt-4o" {
			t.Fatalf("first term = %q, want gpt-4o", parsed.root.children[0].text)
		}
	})

	t.Run("uppercase OR vs lowercase or", func(t *testing.T) {
		parsedOr := parseConversationSearchQuery("postgres OR mysql")
		if parsedOr.root.kind != nodeOr || len(parsedOr.root.children) != 2 {
			t.Fatalf("expected OR node, got %#v", parsedOr.root)
		}

		parsedLower := parseConversationSearchQuery("yes or no")
		if parsedLower.root.kind != nodeAnd || len(parsedLower.root.children) != 3 {
			t.Fatalf("lowercase 'or' should remain a plain term, got %#v", parsedLower.root)
		}
	})

	t.Run("unknown key:value degrades to plain term", func(t *testing.T) {
		parsed := parseConversationSearchQuery("https://example.com:8080 TypeError:undefined")
		if parsed == nil || parsed.root.kind != nodeAnd || len(parsed.root.children) != 2 {
			t.Fatalf("expected 2 plain terms, got %#v", parsed)
		}
		for _, child := range parsed.root.children {
			if child.kind != nodeTerm {
				t.Fatalf("expected plain term, got %#v", child)
			}
		}
	})

	t.Run("unclosed quote degrades safely", func(t *testing.T) {
		parsed := parseConversationSearchQuery(`"connection refused`)
		if parsed == nil || parsed.root.kind != nodeTerm || parsed.root.text != "connection refused" {
			t.Fatalf("expected phrase term, got %#v", parsed)
		}
	})
}

func TestListConversationsForSearchAdvancedGoogleSyntax(t *testing.T) {
	db := openConversationRepositoryTestDB(t)
	repo := NewRepo(db)
	ctx := context.Background()
	now := time.Now()

	projectBackend := models.ConversationProject{
		UserID:   1,
		PublicID: "proj_backend",
		Name:     "后端架构",
		Status:   "active",
	}
	if err := db.Create(&projectBackend).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}

	conv1 := models.Conversation{
		BaseModel:  models.BaseModel{UpdatedAt: now.Add(-1 * time.Hour)},
		UserID:     1,
		ProjectID:  &projectBackend.ID,
		PublicID:   "conv_docker_title",
		Title:      "Docker 部署 Nginx 指南",
		LabelsJSON: `["运维","生产"]`,
		Model:      "claude-3-7-sonnet",
		Provider:   "anthropic",
		SessionKey: "sess_1",
		IsStarred:  true,
		Status:     "active",
	}
	conv2 := models.Conversation{
		BaseModel:  models.BaseModel{UpdatedAt: now},
		UserID:     1,
		PublicID:   "conv_docker_body",
		Title:      "日常排查记录",
		LabelsJSON: `["debug"]`,
		Model:      "gpt-4o",
		Provider:   "openai",
		SessionKey: "sess_2",
		IsStarred:  false,
		Status:     "active",
	}
	conv3 := models.Conversation{
		BaseModel:  models.BaseModel{UpdatedAt: now.Add(-10 * 24 * time.Hour)},
		UserID:     1,
		PublicID:   "conv_mysql_archived",
		Title:      "MySQL 慢查询优化",
		LabelsJSON: `["db"]`,
		Model:      "gpt-4o",
		Provider:   "openai",
		SessionKey: "sess_3",
		IsStarred:  false,
		Status:     "archived",
	}
	for _, c := range []*models.Conversation{&conv1, &conv2, &conv3} {
		if err := db.Create(c).Error; err != nil {
			t.Fatalf("create conv %s: %v", c.PublicID, err)
		}
	}

	messages := []models.Message{
		{
			ConversationID: conv1.ID,
			UserID:         1,
			PublicID:       "msg_1",
			Role:           "user",
			Content:        "帮我写一份 nginx 反向代理配置",
		},
		{
			ConversationID: conv2.ID,
			UserID:         1,
			PublicID:       "msg_2",
			Role:           "assistant",
			Content:        "在 docker 容器里遇到 connection refused 通常是因为 nginx 没监听 0.0.0.0",
		},
		{
			ConversationID: conv3.ID,
			UserID:         1,
			PublicID:       "msg_3",
			Role:           "user",
			Content:        "mysql index 怎么建",
		},
	}
	if err := db.Create(&messages).Error; err != nil {
		t.Fatalf("create messages: %v", err)
	}

	t.Run("space AND + relevance ranks title match above newer body match + returns snippet", func(t *testing.T) {
		results, err := repo.ListConversationsForSearch(ctx, 1, 0, 10, "docker nginx")
		if err != nil {
			t.Fatalf("search error: %v", err)
		}
		if len(results) != 2 {
			t.Fatalf("len(results) = %d, want 2", len(results))
		}
		// conv1 matches both in title (+60), conv2 only in body (0) despite newer updated_at
		if results[0].PublicID != "conv_docker_title" || results[1].PublicID != "conv_docker_body" {
			t.Fatalf("order = [%s, %s], want [conv_docker_title, conv_docker_body]", results[0].PublicID, results[1].PublicID)
		}
		if results[1].SearchMatchMessagePublicID != "msg_2" || !strings.Contains(results[1].SearchMatchSnippet, "connection refused") {
			t.Fatalf("expected snippet from msg_2, got id=%q snippet=%q", results[1].SearchMatchMessagePublicID, results[1].SearchMatchSnippet)
		}
	})

	t.Run("exact phrase", func(t *testing.T) {
		results, err := repo.ListConversationsForSearch(ctx, 1, 0, 10, `"connection refused"`)
		if err != nil {
			t.Fatalf("search error: %v", err)
		}
		if len(results) != 1 || results[0].PublicID != "conv_docker_body" {
			t.Fatalf("got %#v, want only conv_docker_body", results)
		}
	})

	t.Run("exclusion and OR with parens", func(t *testing.T) {
		results, err := repo.ListConversationsForSearch(ctx, 1, 0, 10, "(docker OR mysql) -is:archived")
		if err != nil {
			t.Fatalf("search error: %v", err)
		}
		if len(results) != 2 {
			t.Fatalf("len(results) = %d, want 2 (excluding archived mysql)", len(results))
		}
	})

	t.Run("qualifiers: intitle, from, project, model, is, label, newer_than", func(t *testing.T) {
		cases := []struct {
			query  string
			wantID string
		}{
			{"intitle:nginx", "conv_docker_title"},
			{"from:assistant nginx", "conv_docker_body"},
			{"project:后端", "conv_docker_title"},
			{"model:claude", "conv_docker_title"},
			{"is:starred", "conv_docker_title"},
			{"is:archived", "conv_mysql_archived"},
			{"label:运维", "conv_docker_title"},
			{"newer_than:3d -is:starred", "conv_docker_body"},
			{"older_than:5d", "conv_mysql_archived"},
		}
		for _, tc := range cases {
			results, err := repo.ListConversationsForSearch(ctx, 1, 0, 10, tc.query)
			if err != nil {
				t.Fatalf("query %q error: %v", tc.query, err)
			}
			if len(results) != 1 || results[0].PublicID != tc.wantID {
				gotIDs := make([]string, 0, len(results))
				for _, r := range results {
					gotIDs = append(gotIDs, r.PublicID)
				}
				t.Fatalf("query %q got %v, want [%s]", tc.query, gotIDs, tc.wantID)
			}
		}
	})
}
