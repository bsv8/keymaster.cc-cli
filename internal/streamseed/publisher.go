package streamseed

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/bsv8/StreamSeed/node"
	"github.com/bsv8/StreamSeed/program"
	"github.com/bsv8/StreamSeed/protocol"
)

// Publisher writes immutable StreamSeed objects into a directory scanned by the seller.
type Publisher struct {
	Program program.ProgramObject
	dir     string
	builder *node.NodeBuilder
}

func NewPublisher(root, title, description, coverType string, cover []byte, channelKey protocol.ChannelPublicKey) (*Publisher, error) {
	signer, err := node.GenerateLocalNodeSigner(nil)
	if err != nil {
		return nil, err
	}
	salt, err := protocol.GenerateReleaseSalt()
	if err != nil {
		return nil, err
	}
	object, err := program.BuildProgramObject(program.ProgramInfo{
		Name: title, Description: description, CoverMediaType: coverType, CoverBytes: cover,
		PublishedAtMS: uint64(time.Now().UnixMilli()), ReleaseSalt: salt,
		NodePublisherKey: signer.PublicKey(), ChannelPublisherKey: channelKey,
	})
	if err != nil {
		return nil, err
	}
	builder, err := node.NewNodeBuilderWithReferenceCount(object.StreamID(), signer, 30)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, object.StreamID().Hex())
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	if err := publishObject(dir, "program.cbor", object.Bytes()); err != nil {
		return nil, fmt.Errorf("publish ProgramInfo: %w", err)
	}
	return &Publisher{Program: object, dir: dir, builder: builder}, nil
}

// Ingest publishes the initialization segment and each complete movie fragment.
// A clean EOF after at least one fragment seals the stream.
func (p *Publisher) Ingest(ctx context.Context, input io.Reader) (node.BuiltNode, error) {
	return p.IngestLive(ctx, input, nil)
}

// IngestLive reports the first committed media fragment after the initialization segment.
func (p *Publisher) IngestLive(ctx context.Context, input io.Reader, onFirstFragment func() error) (node.BuiltNode, error) {
	reader := fragmentReader{input: input}
	for {
		if err := ctx.Err(); err != nil {
			return node.BuiltNode{}, err
		}
		block, err := reader.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return node.BuiltNode{}, err
		}
		built, err := p.builder.BuildNextData(ctx, [][]byte{block})
		if err != nil {
			return node.BuiltNode{}, err
		}
		if err := p.publishNode(built); err != nil {
			return node.BuiltNode{}, err
		}
		if reader.hasFragment && onFirstFragment != nil {
			if err := onFirstFragment(); err != nil {
				return node.BuiltNode{}, err
			}
			onFirstFragment = nil
		}
	}
	end, err := p.builder.BuildEnd(ctx)
	if err != nil {
		return node.BuiltNode{}, err
	}
	return end, p.publishNode(end)
}

func (p *Publisher) publishNode(built node.BuiltNode) error {
	return publishObject(p.dir, fmt.Sprintf("%020d.cbor", built.Document().NodeID), built.ObjectBytes())
}

func publishObject(dir, name string, bytes []byte) error {
	// The seller ignores hidden files. Rename exposes only complete objects.
	tmp, err := os.CreateTemp(dir, ".streamseed-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(bytes); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}
