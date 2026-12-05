package httpapi

import (
	"bytes"
	"context"
	"errors"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/getattachment"
)

// AttachmentReader is the getattachment use case as seen by the HTTP adapter.
type AttachmentReader interface {
	Execute(ctx context.Context, in getattachment.Input) (getattachment.Output, error)
}

// GetAttachmentContent handles GET /v1/attachments/{id}/content (04 section 2.7). The bytes are
// sanitized by the worker; the headers keep a browser from sniffing or caching them.
func (s server) GetAttachmentContent(ctx context.Context, req gen.GetAttachmentContentRequestObject) (gen.GetAttachmentContentResponseObject, error) {
	if s.getAttachment == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("get attachment: no actor in context")
	}
	in := getattachment.Input{Actor: actor, AttachmentID: req.Id}
	if req.Params.Reveal != nil {
		in.Reveal = *req.Params.Reveal
	}
	out, err := s.getAttachment.Execute(ctx, in)
	if err != nil {
		return nil, err
	}
	noStore, noSniff, inline := "no-store", "nosniff", "inline"
	headers := gen.GetAttachmentContent200ResponseHeaders{CacheControl: &noStore, XContentTypeOptions: &noSniff, ContentDisposition: &inline}
	body, length := bytes.NewReader(out.Bytes), int64(len(out.Bytes))
	switch out.MediaType {
	case attachment.MediaJPEG:
		return gen.GetAttachmentContent200ImagejpegResponse{Body: body, Headers: headers, ContentLength: length}, nil
	case attachment.MediaPNG:
		return gen.GetAttachmentContent200ImagepngResponse{Body: body, Headers: headers, ContentLength: length}, nil
	case attachment.MediaGIF:
		return gen.GetAttachmentContent200ImagegifResponse{Body: body, Headers: headers, ContentLength: length}, nil
	case attachment.MediaWebP:
		return gen.GetAttachmentContent200ImagewebpResponse{Body: body, Headers: headers, ContentLength: length}, nil
	}
	return nil, errors.New("attachment has an unknown sanitized media type")
}
