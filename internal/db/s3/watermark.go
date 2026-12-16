package s3

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/bits"
	"sync"
)

func (d *Driver) WriteWatermark(ctx context.Context, bucket string) (string, error) {
	var (
		mu  sync.Mutex
		sum listingSum
	)
	err := d.walkShards(ctx, d.listV2Page(bucket), func(_ context.Context, page []objRef) error {
		part := listingSum{}
		part.addAll(page)
		mu.Lock()
		sum.merge(part)
		mu.Unlock()
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("s3: write watermark of %q: %w", bucket, err)
	}
	return sum.String(), nil
}

type listingSum [4]uint64

func (s *listingSum) addAll(objs []objRef) {
	buf := make([]byte, 0, 256)
	for _, o := range objs {
		buf = appendObjectIdentity(buf[:0], o)
		digest := sha256.Sum256(buf)
		var word listingSum
		for i := range word {
			word[i] = binary.BigEndian.Uint64(digest[i*8:])
		}
		s.merge(word)
	}
}

func appendObjectIdentity(buf []byte, o objRef) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(o.key)))
	buf = append(buf, o.key...)
	buf = binary.AppendUvarint(buf, uint64(len(o.etag)))
	buf = append(buf, o.etag...)
	return binary.AppendVarint(buf, o.size)
}

func (s *listingSum) merge(o listingSum) {
	var carry uint64
	for i := len(s) - 1; i >= 0; i-- {
		s[i], carry = bits.Add64(s[i], o[i], carry)
	}
}

func (s listingSum) String() string {
	var out [32]byte
	for i, w := range s {
		binary.BigEndian.PutUint64(out[i*8:], w)
	}
	return hex.EncodeToString(out[:])
}
