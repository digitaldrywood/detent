package hubserver

import "github.com/digitaldrywood/detent/internal/hubserver/conversations/contenthttp"

const attachmentMetadataBase = contenthttp.AttachmentMetadataBase

type cloudContentField struct {
	name  string
	value string
}

var cloudContentAttachmentReferences = contenthttp.CloudContentAttachmentReferences
