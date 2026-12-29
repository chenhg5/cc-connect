package wecom

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"io"
	"path/filepath"
	"strings"
)

// WeCom may return an opaque, extensionless download name. Office documents
// look like ordinary ZIPs to http.DetectContentType. Keep supplied extensions
// and only infer a suffix when the package identifies a supported main part.
func inboundFileMetadata(name string, data []byte) (string, string) {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == ".." {
		base = "attachment"
	}
	if filepath.Ext(base) == "" && bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		if ext, typ := officeDocumentType(data); ext != "" {
			return base + ext, typ
		}
	}
	return base, wecomInboundFileMime(base, data)
}

// Only read the content type manifest. A directory such as word/ alone
// cannot distinguish a document from a template or a macro-enabled file.
func officeDocumentType(data []byte) (string, string) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", ""
	}
	const maxManifest = 1 << 20
	var manifest *zip.File
	var part, ext, typ string
	for _, file := range zr.File {
		switch file.Name {
		case "[Content_Types].xml":
			if manifest != nil || file.UncompressedSize64 > maxManifest {
				return "", ""
			}
			manifest = file
			continue
		case "word/document.xml":
			ext, typ = ".docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		case "xl/workbook.xml":
			ext, typ = ".xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
		case "ppt/presentation.xml":
			ext, typ = ".pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation"
		default:
			continue
		}
		if part != "" {
			return "", ""
		}
		part = "/" + file.Name
	}
	if manifest == nil || part == "" {
		return "", ""
	}
	r, err := manifest.Open()
	if err != nil {
		return "", ""
	}
	defer func() { _ = r.Close() }()
	raw, err := io.ReadAll(io.LimitReader(r, maxManifest+1))
	if err != nil || len(raw) > maxManifest {
		return "", ""
	}
	var types struct {
		XMLName   xml.Name `xml:"Types"`
		Overrides []struct {
			Name string `xml:"PartName,attr"`
			Type string `xml:"ContentType,attr"`
		} `xml:"Override"`
	}
	if xml.Unmarshal(raw, &types) != nil {
		return "", ""
	}
	for _, v := range types.Overrides {
		if v.Name == part && v.Type == typ+".main+xml" {
			return ext, typ
		}
	}
	return "", ""
}
