package wecom

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	wordMIME   = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	excelMIME  = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	slidesMIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
)

func officeTestZIP(t *testing.T, manifest string, parts ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range append(parts, "[Content_Types].xml") {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "[Content_Types].xml" {
			if _, err := w.Write([]byte(manifest)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func officeManifest(part, mime string) string {
	return fmt.Sprintf(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/%s" ContentType="%s.main+xml"/></Types>`, part, mime)
}

func TestInboundFileMetadata_OfficePackages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ part, ext, mime string }{
		{"word/document.xml", ".docx", wordMIME},
		{"xl/workbook.xml", ".xlsx", excelMIME},
		{"ppt/presentation.xml", ".pptx", slidesMIME},
	} {
		data := officeTestZIP(t, officeManifest(tc.part, tc.mime), tc.part)
		for _, name := range []string{"../合同", ""} {
			want := "合同" + tc.ext
			if name == "" {
				want = "attachment" + tc.ext
			}
			if got, typ := inboundFileMetadata(name, data); got != want || typ != tc.mime {
				t.Errorf("%s: got %q (%s), want %q (%s)", tc.part, got, typ, want, tc.mime)
			}
		}
	}
}

func TestInboundFileMetadata_LeavesOtherDownloadsAlone(t *testing.T) {
	t.Parallel()
	const part = "word/document.xml"
	manifest := officeManifest(part, wordMIME)
	for _, tc := range []struct {
		description, name string
		data              []byte
	}{
		{"existing extension", "report.zip", officeTestZIP(t, manifest, part)},
		{"ordinary archive", "notes", officeTestZIP(t, "", "notes.txt")},
		{"broken archive", "broken", []byte("PK\x03\x04bad")},
		{"missing part", "report", officeTestZIP(t, manifest, "word/styles.xml")},
		{"mixed main parts", "mixed", officeTestZIP(t, manifest, part, "xl/workbook.xml")},
		{"malformed manifest", "broken", officeTestZIP(t, "<Types>", part)},
		{"oversized manifest", "large", officeTestZIP(t, manifest+strings.Repeat(" ", 1<<20), part)},
		{"macro enabled", "macro", officeTestZIP(t, officeManifest(part, "application/vnd.ms-word.document.macroEnabled"), part)},
		{"other data", "image", []byte("ordinary text")},
	} {
		got, typ := inboundFileMetadata(tc.name, tc.data)
		if got != tc.name || typ != wecomInboundFileMime(tc.name, tc.data) {
			t.Errorf("%s: unexpected metadata %q (%s)", tc.description, got, typ)
		}
	}
}

func TestDeliverWSMediaInbound_ExtensionlessDOCXGetsDetectedNameAndMIME(t *testing.T) {
	t.Parallel()
	const part = "word/document.xml"
	docx := officeTestZIP(t, officeManifest(part, wordMIME), part)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="aaaa"`)
		_, _ = w.Write(docx)
	}))
	defer srv.Close()

	p, captured := newCapturedWSPlatform()
	for _, quoted := range []bool{false, true} {
		var current, quote wsInboundParts
		if quoted {
			quote.content = []string{wsQuotedFileUnavailable}
			quote.files = []wsMediaRef{{URL: srv.URL, markerSlot: 1}}
		} else {
			current.files = []wsMediaRef{{URL: srv.URL}}
		}
		p.deliverWSMediaInbound(&wsMsgCallbackBody{MsgID: "extensionless-docx"}, "wecom:user", "", wsReplyContext{}, current, quote, false)
		select {
		case msg := <-captured:
			if len(msg.Files) != 1 {
				t.Fatalf("got %d files, want one", len(msg.Files))
			}
			f := msg.Files[0]
			if f.FileName != "aaaa.docx" || f.MimeType != wordMIME || !bytes.Equal(f.Data, docx) {
				t.Errorf("quoted=%t: got %q (%s), want aaaa.docx and unchanged Word content", quoted, f.FileName, f.MimeType)
			}
			if quoted && !strings.Contains(msg.ExtraContent, "[file: aaaa.docx]") {
				t.Errorf("quote lost inferred name: %q", msg.ExtraContent)
			}
		case <-time.After(time.Second):
			t.Fatal("attachment was not delivered")
		}
	}
}
