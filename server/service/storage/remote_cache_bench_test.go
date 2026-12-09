//go:build linux

package storage

import (
	"bytes"
	"context"
	"testing"
)

func BenchmarkPagedImageCachedUSBReads(b *testing.B) {
	const chunks = 8
	image := &pagedImage{
		size: chunks * remoteChunkSize, chunkSize: remoteChunkSize,
		cacheDir: b.TempDir(), maxChunks: chunks,
	}
	block := bytes.Repeat([]byte{0x37}, remoteChunkSize)
	for index := int64(0); index < chunks; index++ {
		if err := image.writeChunk(index, block); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()
	output := make([]byte, 4096)
	b.SetBytes(int64(len(output)))
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		offset := int64((index*8191) % (chunks*remoteChunkSize - len(output)))
		if n, err := image.readAt(ctx, output, offset); err != nil || n != len(output) || output[0] != 0x37 {
			b.Fatalf("read %d bytes at %d: %v", n, offset, err)
		}
	}
}
