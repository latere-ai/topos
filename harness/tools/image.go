// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/base64"
	"fmt"
	"io"
	"strings"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"
)

// ShownImage is b as a request may carry it: an image of a format and
// size read returns, under the media type its bytes show, and a line that
// names the image in place of any other, since a provider refuses the
// whole request over one image it does not take. A block that is no image,
// and an image named by its address, are returned as they are.
func ShownImage(b lux.Block) lux.Block {
	if b.Type != ir.BlockImage || b.Image == nil || b.Image.URL != "" {
		return b
	}
	var head [12]byte
	data := base64.NewDecoder(base64.StdEncoding, strings.NewReader(b.Image.Data))
	n, err := io.ReadFull(data, head[:])
	size := int64(n)
	if err == nil {
		var rest int64
		rest, err = io.Copy(io.Discard, data)
		size += rest
	}
	media := ImageType(head[:n])
	if err != nil || media == "" || size > ReadMaxImage {
		return lux.Block{Type: ir.BlockText, Text: fmt.Sprintf("[image not shown: %s, %d bytes]", b.Image.MediaType, size), CacheHint: b.CacheHint}
	}
	b.Image = &lux.Image{MediaType: media, Data: b.Image.Data}
	return b
}
