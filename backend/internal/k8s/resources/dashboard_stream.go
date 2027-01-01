package resources

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"

	"github.com/kubecenter/kubecenter/internal/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	kjson "sigs.k8s.io/json"
)

var errDashboardPage = errors.New("invalid remote dashboard page")

type dashboardItem[T any] interface {
	*T
	Unmarshal([]byte) error
}

// Use the existing impersonated REST client and byte-budgeted context. Stream
// handles HTTP errors (notably a late 401/403) before returning a body.
// Hold only decoded items until foldPages checks the complete page's object
// budget. A malformed page must never contribute even one partial result.
func dashboardPage[T any, P dashboardItem[T]](ctx context.Context, cs *kubernetes.Clientset, opts metav1.ListOptions, resource, kind string) ([]P, string, error) {
	body, err := cs.CoreV1().RESTClient().Get().UseProtobufAsDefault().Resource(resource).VersionedParams(&opts, scheme.ParameterCodec).Stream(ctx)
	if err != nil {
		return nil, "", err
	}
	defer body.Close()
	var page dashboardItems[T, P]
	// The transport counts actual bytes across all sections. Also bound a
	// single page for injected clients without the shared transport.
	limit := &io.LimitedReader{R: body, N: remoteDashboardBytes + 1}
	r := bufio.NewReader(limit)
	prefix, _ := r.Peek(4)
	if string(prefix) == "k8s\x00" {
		_, _ = r.Discard(4)
		err = page.protobuf(ctx, r)
	} else {
		err = page.json(ctx, r)
	}
	if err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	// As in client-go Result.Into, honor Status objects even under a
	// successful HTTP code. A refusal must discard all earlier pages.
	if page.kind == "Status" || (page.kind == "" && page.status.Status == metav1.StatusFailure) {
		return nil, "", apierrors.FromObject(&page.status)
	}
	// A typed decoder fills in absent type metadata from its target. An
	// explicitly different schema must never be interpreted as this list.
	if limit.N == 0 || !page.seenItems || (page.kind != "" && page.kind != kind) || (page.version != "" && page.version != "v1") {
		return nil, "", errDashboardPage
	}
	return page.items, page.metadata.Continue, nil
}

type dashboardItems[T any, P dashboardItem[T]] struct {
	block         []T
	kind, version string
	metadata      metav1.ListMeta
	items         []P
	seenItems     bool
	status        metav1.Status
}

// Allocate small blocks as items arrive. Reusing one object would alias
// nested metadata, while allocating all 500 penalizes small clusters.
func (p *dashboardItems[T, P]) newItem() P {
	if len(p.block) == 0 {
		p.block = make([]T, min(16, len(p.items)+1))
	}
	item := &p.block[0]
	p.block = p.block[1:]
	return item
}

func (p *dashboardItems[T, P]) json(ctx context.Context, r io.Reader) error {
	dec := kjson.NewDecoderCaseSensitivePreserveInts(r)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errDashboardPage
	}
	seen := make(map[string]bool)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return errDashboardPage
		}
		// Bound bookkeeping independently of count or size of unknown fields.
		if len(seen) >= 32 {
			return errDashboardPage
		}
		seen[name] = true
		switch name {
		case "apiVersion":
			err = dec.Decode(&p.version)
		case "kind":
			err = dec.Decode(&p.kind)
		case "metadata":
			err = dec.Decode(&p.metadata)
		case "code":
			err = dec.Decode(&p.status.Code)
		case "reason":
			err = dec.Decode(&p.status.Reason)
		case "status":
			err = dec.Decode(&p.status.Status)
		case "items":
			p.seenItems = true
			tok, e := dec.Token()
			if e != nil {
				return e
			}
			if tok == nil { // Kubernetes represents a nil item slice as null.
				continue
			}
			if tok != json.Delim('[') {
				return errDashboardPage
			}
			var item P
			for dec.More() {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if len(p.items) >= k8s.RemoteListPageSize {
					return errDashboardPage
				}
				item = p.newItem()
				if err := dec.Decode(&item); err != nil {
					return err
				}
				if item == nil {
					return errDashboardPage
				}
				p.items = append(p.items, item)
			}
			if tok, e := dec.Token(); e != nil || tok != json.Delim(']') {
				return errDashboardPage
			}
		default:
			var ignored json.RawMessage
			err = dec.Decode(&ignored)
		}
		if err != nil {
			return err
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return errDashboardPage
	}
	if _, err := dec.Token(); err != io.EOF {
		return errDashboardPage
	}
	return nil
}

// Kubernetes protobuf wraps a length-delimited list in runtime.Unknown.
// Decode only the framing here. Generated Kubernetes decoders still own the
// metadata and every object. No allocation is sized from a wire length.
func (p *dashboardItems[T, P]) protobuf(ctx context.Context, r *bufio.Reader) error {
	var scratch dashboardScratch
	var seenType bool
	for {
		tag, n, err := dashboardField(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch tag {
		case 1:
			if seenType {
				return errDashboardPage
			}
			seenType = true
			var tm runtime.TypeMeta
			if err := readDashboardField(r, n, &scratch, &tm); err != nil {
				return err
			}
			p.kind, p.version = tm.Kind, tm.APIVersion
		case 2:
			if p.seenItems {
				return errDashboardPage
			}
			p.seenItems = true
			if p.kind == "Status" {
				if err := readDashboardField(r, n, &scratch, &p.status); err != nil {
					return err
				}
				continue
			}
			payload := &io.LimitedReader{R: r, N: n}
			if err := p.protoList(ctx, bufio.NewReader(payload), &scratch); err != nil {
				return err
			}
			if payload.N != 0 {
				return io.ErrUnexpectedEOF
			}
		default:
			if _, err := io.CopyN(io.Discard, r, n); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *dashboardItems[T, P]) protoList(ctx context.Context, r *bufio.Reader, scratch *dashboardScratch) error {
	var seenMeta bool
	for {
		tag, n, err := dashboardField(r)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch tag {
		case 1:
			if seenMeta {
				return errDashboardPage
			}
			seenMeta = true
			if err := readDashboardField(r, n, scratch, &p.metadata); err != nil {
				return err
			}
		case 2:
			if len(p.items) >= k8s.RemoteListPageSize {
				return errDashboardPage
			}
			item := p.newItem()
			if err := readDashboardField(r, n, scratch, item); err != nil {
				return err
			}
			p.items = append(p.items, item)
		default:
			if _, err := io.CopyN(io.Discard, r, n); err != nil {
				return err
			}
		}
	}
}

func dashboardField(r *bufio.Reader) (uint64, int64, error) {
	tag, err := binary.ReadUvarint(r)
	if err != nil {
		return 0, 0, err
	}
	n, err := binary.ReadUvarint(r)
	if err != nil || tag>>3 == 0 || tag>>3 > (1<<29)-1 || tag&7 != 2 || n > remoteDashboardBytes {
		return 0, 0, errDashboardPage
	}
	return tag >> 3, int64(n), nil
}

// Generated item decoders own their output, including FieldsV1.SetRawBytes.
// Only the encoded scratch is reused, and never outside this page.
type dashboardScratch struct {
	bytes.Buffer
	field io.LimitedReader
}

func readDashboardField(r *bufio.Reader, n int64, scratch *dashboardScratch, dst interface{ Unmarshal([]byte) error }) error {
	scratch.Reset()
	scratch.field = io.LimitedReader{R: r, N: n}
	if size, err := scratch.ReadFrom(&scratch.field); err != nil {
		return err
	} else if size != n {
		return io.ErrUnexpectedEOF
	}
	return dst.Unmarshal(scratch.Bytes())
}
