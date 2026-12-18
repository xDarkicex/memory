package memory

import "unsafe"

// TypedIDMap is the type-safe wrapper for IDMap. V must be allocated off heap;
// storing a Go heap pointer makes it invisible to the garbage collector.
type TypedIDMap[V any] IDMap

func NewTypedIDMap[V any](cfg IDMapConfig) (*TypedIDMap[V], error) {
	raw, err := NewIDMap(cfg)
	if err != nil {
		return nil, err
	}
	return (*TypedIDMap[V])(raw), nil
}

func (m *TypedIDMap[V]) PutString(id string, value *V) error {
	return (*IDMap)(m).PutString(id, unsafe.Pointer(value))
}

func (m *TypedIDMap[V]) PutBytes(id []byte, value *V) error {
	return (*IDMap)(m).PutBytes(id, unsafe.Pointer(value))
}

func (m *TypedIDMap[V]) PutStringIfAbsent(id string, value *V) (*V, bool, error) {
	ptr, inserted, err := (*IDMap)(m).PutStringIfAbsent(id, unsafe.Pointer(value))
	return (*V)(ptr), inserted, err
}

func (m *TypedIDMap[V]) PutBytesIfAbsent(id []byte, value *V) (*V, bool, error) {
	ptr, inserted, err := (*IDMap)(m).PutBytesIfAbsent(id, unsafe.Pointer(value))
	return (*V)(ptr), inserted, err
}

func (m *TypedIDMap[V]) GetString(id string) (*V, bool) {
	ptr, found := (*IDMap)(m).GetString(id)
	return (*V)(ptr), found
}

func (m *TypedIDMap[V]) GetBytes(id []byte) (*V, bool) {
	ptr, found := (*IDMap)(m).GetBytes(id)
	return (*V)(ptr), found
}

func (m *TypedIDMap[V]) DeleteString(id string) bool { return (*IDMap)(m).DeleteString(id) }

func (m *TypedIDMap[V]) DeleteBytes(id []byte) bool { return (*IDMap)(m).DeleteBytes(id) }

func (m *TypedIDMap[V]) Free() error { return (*IDMap)(m).Free() }
