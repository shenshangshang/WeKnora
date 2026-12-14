package service

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type markerChat struct {
	graphReplyChat
	calls  int
	during func()
	err    error
}

func (m *markerChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	m.calls++
	if m.during != nil {
		m.during()
	}
	return &types.ChatResponse{Content: `[{"entity":"A"}]`, FinishReason: "stop"}, m.err
}

type markerGraph struct {
	interfaces.RetrieveGraphRepository
	writes int
}

func (g *markerGraph) AddGraph(context.Context, types.NameSpace, []*types.GraphData) error {
	g.writes++
	return nil
}

func TestGraphExtractSnapshot(t *testing.T) {
	for _, scenario := range []string{"during extraction", "before write content", "before write metadata", "config change", "unchanged", "failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "chunks.db")), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { sqlDB.Close() })
			require.NoError(t, db.AutoMigrate(&types.Chunk{}))
			require.NoError(t, db.Create(&types.Chunk{ID: "c1", TenantID: 1, KnowledgeBaseID: "kb1", Content: "A"}).Error)
			repo := repository.NewChunkRepository(db)
			cfg := &types.ExtractConfig{Enabled: true, Nodes: []*types.GraphNode{{Name: "one"}}}
			model := &markerChat{}
			graph := &markerGraph{}
			svc := &ChunkExtractService{
				template:          &types.PromptTemplateStructured{Description: "extract"},
				modelService:      &stubModelService{chatModel: model},
				knowledgeBaseRepo: graphKBRepo{kb: &types.KnowledgeBase{ID: "kb1", ExtractConfig: cfg}},
				chunkRepo:         repo, graphEngine: graph,
			}
			payload, err := json.Marshal(types.ExtractChunkPayload{TenantID: 1, ChunkID: "c1", ModelID: "m1"})
			require.NoError(t, err)
			run := func() error { return svc.Handle(ctx, asynq.NewTask(types.TypeChunkExtract, payload)) }
			read := func() *types.Chunk {
				c, err := repo.GetChunkByID(ctx, 1, "c1")
				require.NoError(t, err)
				return c
			}
			// Wait for a separate writer at a precise boundary, without timers.
			edit := func() {
				done := make(chan error, 1)
				go func() {
					query := `UPDATE chunks SET content='B' WHERE id='c1'`
					if scenario == "before write metadata" {
						query = `UPDATE chunks SET metadata='{"other":"new"}' WHERE id='c1'`
					}
					_, err := sqlDB.Exec(query)
					done <- err
				}()
				require.NoError(t, <-done)
			}
			switch scenario {
			case "during extraction":
				model.during = edit
			case "before write content", "before write metadata":
				require.NoError(t, db.Callback().Update().Before("gorm:begin_transaction").Register("test:concurrent_edit", func(*gorm.DB) { edit() }))
			case "failure":
				model.err = errors.New("model failed")
			case "config change", "unchanged":
				require.NoError(t, run())
				require.Equal(t, graphExtractConfigFingerprint("m1", *cfg), readGraphExtractMarker(read().Metadata)["fingerprint"])
				if scenario == "config change" {
					cfg.Nodes[0].Name = "two"
				}
			}
			err = run()
			c := read()
			marker := readGraphExtractMarker(c.Metadata)
			if scenario == "failure" {
				require.ErrorIs(t, err, model.err)
				require.Nil(t, marker)
				require.Zero(t, graph.writes)
				return
			}
			require.NoError(t, err)
			if scenario == "during extraction" || scenario == "before write content" {
				require.Equal(t, "B", c.Content)
				require.Nil(t, marker)
				require.Equal(t, 1, model.calls)
				return
			}
			if scenario == "before write metadata" {
				require.Equal(t, "new", readGraphExtractMeta(c.Metadata)["other"])
			}
			want := 1
			if scenario == "config change" {
				want = 2
			}
			require.Equal(t, want, model.calls)
			require.Equal(t, want, graph.writes)
			require.Equal(t, graphExtractContentHash("A"), marker["content_hash"])
			require.Equal(t, graphExtractConfigFingerprint("m1", *cfg), marker["fingerprint"])
		})
	}
}
