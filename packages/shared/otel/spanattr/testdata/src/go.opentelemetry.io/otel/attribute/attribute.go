// Stub of go.opentelemetry.io/otel/attribute for analysistest fixtures.
package attribute

type Key string

type KeyValue struct {
	Key   Key
	Value any
}

func String(k, v string) KeyValue      { return KeyValue{Key(k), v} }
func Int(k string, v int) KeyValue     { return KeyValue{Key(k), v} }
func Int64(k string, v int64) KeyValue { return KeyValue{Key(k), v} }
func Bool(k string, v bool) KeyValue   { return KeyValue{Key(k), v} }
func (k Key) String(v string) KeyValue { return KeyValue{k, v} }
func (k Key) Int64(v int64) KeyValue   { return KeyValue{k, v} }
