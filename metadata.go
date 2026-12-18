package memory

import "unsafe"

// Metadata tables contain only scalars and pointers into live mappings.
// Never store Go heap pointers here. All table strides are word aligned.
type metadataRegion struct {
	base unsafe.Pointer
	size uint64
}

func mapMetadata(count int, stride uintptr) (metadataRegion, error) {
	if count <= 0 || uintptr(count) > (^uintptr(0)>>1)/stride {
		return metadataRegion{}, ErrInvalidSize
	}
	size := uint64(uintptr(count) * stride)
	addr, err := mmapRawAnonymous(size)
	if err != nil {
		return metadataRegion{}, err
	}
	return metadataRegion{unsafe.Pointer(addr), size}, nil
}

func (r *metadataRegion) free() error {
	if r.base == nil {
		return nil
	}
	if err := munmapRaw(uintptr(r.base), r.size); err != nil {
		return err
	}
	*r = metadataRegion{}
	return nil
}

// takeTable carves a table from a cursor local to the constructor.
func takeTable[T any](cursor *unsafe.Pointer, count int) []T {
	p := (*T)(*cursor)
	*cursor = unsafe.Add(*cursor, uintptr(count)*unsafe.Sizeof(*p))
	return unsafe.Slice(p, count)
}
