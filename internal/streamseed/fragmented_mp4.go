package streamseed

import (
	"encoding/binary"
	"fmt"
	"io"

	"github.com/bsv8/StreamSeed/protocol"
)

type fragmentReader struct {
	input       io.Reader
	initialized bool
	hasFragment bool
	finished    bool
}

func (r *fragmentReader) next() ([]byte, error) {
	var segment []byte
	hasMovieFragment := false
	const limit = protocol.MaxMediaContainerBytes - 8 // CBOR array and byte-string headers.
	for {
		var header [16]byte
		_, err := io.ReadFull(r.input, header[:8])
		if err == io.EOF {
			if len(segment) == 0 && r.hasFragment {
				return nil, io.EOF
			}
			return nil, io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, err
		}

		size := uint64(binary.BigEndian.Uint32(header[:4]))
		headerSize := 8
		if size == 1 {
			if _, err := io.ReadFull(r.input, header[8:]); err != nil {
				return nil, err
			}
			size = binary.BigEndian.Uint64(header[8:])
			headerSize = 16
		}
		kind := string(header[4:8])
		if size < uint64(headerSize) || size > uint64(limit-len(segment)) {
			return nil, fmt.Errorf("fMP4 %s box exceeds available segment size or has no explicit length", kind)
		}
		if r.finished {
			return nil, fmt.Errorf("unexpected fMP4 box %s after mfra", kind)
		}
		start := len(segment)
		segment = append(segment, header[:headerSize]...)
		segment = append(segment, make([]byte, int(size)-headerSize)...)
		if _, err := io.ReadFull(r.input, segment[start+headerSize:]); err != nil {
			return nil, err
		}

		if !r.initialized {
			if start == 0 && kind != "ftyp" {
				return nil, fmt.Errorf("fMP4 stream must start with ftyp")
			}
			switch kind {
			case "ftyp", "free":
				continue
			case "moov":
				r.initialized = true
				return segment, nil
			default:
				return nil, fmt.Errorf("unexpected fMP4 initialization box %s", kind)
			}
		}

		switch kind {
		case "styp", "sidx", "emsg", "prft", "free":
			continue
		case "moof":
			if hasMovieFragment {
				return nil, fmt.Errorf("fMP4 fragment is missing mdat")
			}
			hasMovieFragment = true
		case "mdat":
			if !hasMovieFragment {
				return nil, fmt.Errorf("fMP4 mdat has no preceding moof")
			}
			r.hasFragment = true
			return segment, nil
		case "mfra":
			if start != 0 || !r.hasFragment {
				return nil, fmt.Errorf("unexpected fMP4 trailer")
			}
			r.finished = true
			segment = nil
		default:
			return nil, fmt.Errorf("unexpected fMP4 media box %s", kind)
		}
	}
}
