package test

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"go.mongodb.org/mongo-driver/bson"
	mongodrv "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/address"
	"go.mongodb.org/mongo-driver/mongo/description"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/x/bsonx/bsoncore"
	"go.mongodb.org/mongo-driver/x/mongo/driver"
	"go.mongodb.org/mongo-driver/x/mongo/driver/drivertest"
)

// MongoBenchHandler inspects the incoming MongoDB wire command and returns
// a full BSON command response document (e.g. ok:1 + cursor firstBatch).
type MongoBenchHandler func(cmd bson.Raw) bson.D

type mockMongoRTTMonitor struct{}

func (mockMongoRTTMonitor) EWMA() time.Duration { return 0 }
func (mockMongoRTTMonitor) Min() time.Duration  { return 0 }
func (mockMongoRTTMonitor) P90() time.Duration  { return 0 }
func (mockMongoRTTMonitor) Reset()              {}
func (mockMongoRTTMonitor) Stats() string       { return "" }

type mockMongoDeployment struct {
	server *mockMongoServer
}

func (d *mockMongoDeployment) SelectServer(_ context.Context, _ description.ServerSelector) (driver.Server, error) {
	return d.server, nil
}

func (d *mockMongoDeployment) Kind() description.TopologyKind {
	return description.Single
}

type mockMongoServer struct {
	handler MongoBenchHandler
}

func (s *mockMongoServer) Connection(_ context.Context) (driver.Connection, error) {
	return &mockMongoConn{handler: s.handler}, nil
}

func (s *mockMongoServer) RTTMonitor() driver.RTTMonitor {
	return mockMongoRTTMonitor{}
}

type mockMongoConn struct {
	mu      sync.Mutex
	handler MongoBenchHandler
	reply   []byte
}

func (c *mockMongoConn) WriteWireMessage(_ context.Context, wm []byte) error {
	doc, err := drivertest.GetCommandFromMsgWireMessage(wm)
	if err != nil {
		doc, err = drivertest.GetCommandFromQueryWireMessage(wm)
		if err != nil {
			return err
		}
	}
	var resp bson.D
	if c.handler != nil {
		resp = c.handler(bson.Raw(doc))
	}
	if resp == nil {
		resp = bson.D{{Key: "ok", Value: int32(1)}}
	}
	raw, err := bson.Marshal(resp)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.reply = drivertest.MakeReply(bsoncore.Document(raw))
	c.mu.Unlock()
	return nil
}

func (c *mockMongoConn) ReadWireMessage(_ context.Context) ([]byte, error) {
	c.mu.Lock()
	out := c.reply
	c.reply = nil
	c.mu.Unlock()
	return out, nil
}

func (c *mockMongoConn) Description() description.Server {
	return description.Server{
		Addr:        address.Address("mock-mongo:27017"),
		Kind:        description.Standalone,
		WireVersion: &description.VersionRange{Min: 0, Max: 21},
	}
}

func (c *mockMongoConn) Close() error               { return nil }
func (c *mockMongoConn) ID() string                 { return "mock-mongo-conn" }
func (c *mockMongoConn) ServerConnectionID() *int64 { return nil }
func (c *mockMongoConn) DriverConnectionID() uint64 { return 1 }
func (c *mockMongoConn) Address() address.Address   { return address.Address("mock-mongo:27017") }
func (c *mockMongoConn) Stale() bool                { return false }
func (c *mockMongoConn) OIDCTokenGenID() uint64     { return 0 }
func (c *mockMongoConn) SetOIDCTokenGenID(uint64)   {}

// EmptyCursorResponse returns an empty MongoDB cursor response for the given namespace.
func EmptyCursorResponse(ns string) bson.D {
	return bson.D{
		{Key: "cursor", Value: bson.D{
			{Key: "id", Value: int64(0)},
			{Key: "ns", Value: ns},
			{Key: "firstBatch", Value: bson.A{}},
		}},
		{Key: "ok", Value: int32(1)},
	}
}

// CursorResponse returns a MongoDB cursor response containing docs for the given namespace.
func CursorResponse(ns string, docs bson.A) bson.D {
	if docs == nil {
		docs = bson.A{}
	}
	return bson.D{
		{Key: "cursor", Value: bson.D{
			{Key: "id", Value: int64(0)},
			{Key: "ns", Value: ns},
			{Key: "firstBatch", Value: docs},
		}},
		{Key: "ok", Value: int32(1)},
	}
}

// SetupMockMongoDBTB creates a stateless, unlimited-iteration mock *mongodrv.Database suitable for
// both unit tests and *testing.B stress benchmarks. It registers cleanup via tb.Cleanup.
func SetupMockMongoDBTB(tb testing.TB, handler MongoBenchHandler) *mongodrv.Database {
	tb.Helper()
	dep := &mockMongoDeployment{server: &mockMongoServer{handler: handler}}
	opts := options.Client()
	opts.Deployment = dep
	client, err := mongodrv.Connect(context.Background(), opts)
	if err != nil {
		tb.Fatalf("SetupMockMongoDBTB connect failed: %v", err)
	}
	restore := ResetCollections()
	tb.Cleanup(func() {
		restore()
		_ = client.Disconnect(context.Background())
	})
	return client.Database("numan_bench")
}

// NewBenchCollection builds a *mongo.Collection backed by the provided mock database.
func NewBenchCollection(db *mongodrv.Database, name string, schema map[string]reflect.Kind) *mongo.Collection {
	return &mongo.Collection{
		Name:   name,
		Schema: schema,
		DB:     db,
	}
}
