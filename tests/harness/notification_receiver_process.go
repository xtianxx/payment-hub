//go:build integration

package harness

import "testing"

// Schema exposes the isolated schema owned by the fixture so a same-database
// helper process can attach to the same durable Mock tables. Only the fixture
// that created the schema owns its cleanup.
func (f *NotificationFixture) Schema() string {
	if f == nil {
		return ""
	}
	return f.schema
}

// ReceiverForSchema builds a receiver over an existing fixture schema without
// taking ownership of that schema's lifecycle.
func ReceiverForSchema(t testing.TB, schema, clientID string, key []byte) *NotificationReceiver {
	t.Helper()
	return (&NotificationFixture{
		db:     OpenCommittedPostgresPool(t),
		schema: schema,
	}).Receiver(clientID, key)
}
