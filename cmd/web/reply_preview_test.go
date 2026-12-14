package main

import (
	"bufio"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

func TestReplyPreviewIsolationAndResume(t *testing.T) {
	p := new(replyPreviews)
	key := previewKey{webOwner, streamSID}
	r := previewReader{previews: p, key: key}
	publish := func(after int64, text string) { p.publish(webOwner, streamSID, "r_fixture001", after, text) }
	publish(3, "你")
	for _, other := range []previewKey{
		{auth.Principal{TenantID: webOwner.TenantID, UserID: "other"}, streamSID},
		{auth.Principal{TenantID: "other", UserID: webOwner.UserID}, streamSID},
		{webOwner, "s_other0001"},
	} {
		reader := previewReader{previews: p, key: other}
		if reader.next() != "" {
			t.Fatal("cross-owner or cross-session text")
		}
	}
	check := func(reader *previewReader, want string) {
		t.Helper()
		frame := readWire(t, bufio.NewReader(strings.NewReader(reader.next())))
		if frame.kind != "reply_delta" || frame.id != "" || !strings.Contains(frame.data, want) || reader.next() != "" {
			t.Fatal("unexpected preview or duplicate")
		}
	}
	check(&r, `"after_seq":"3","reset":true,"text":"你"`)
	publish(3, "好")
	publish(3, "！")
	check(&r, `"reset":false,"text":"好！"`)
	check(&previewReader{previews: p, key: key}, `"reset":true,"text":"你好！"`)
	publish(8, "新回复")
	check(&r, `"after_seq":"8","reset":true,"text":"新回复"`)
	publish(0, "")
	if len(p.active) != 0 {
		t.Fatal("preview retained after completion")
	}
}

func TestReplyPreviewChecksGrantBeforeEachWrite(t *testing.T) {
	p, c, _ := streamPlatform(t)
	p.streams.previews = new(replyPreviews)
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	defer srv.CloseClientConnections()
	in := openWire(t, streamGET(t, srv, c, "?after_seq=3", ""))
	if readWire(t, in).kind != "run_state" {
		t.Fatal("missing initial state")
	}
	p.streams.previews.publish(webOwner, streamSID, "r_fixture001", 3, "first")
	if f := readWire(t, in); f.kind != "reply_delta" || f.id != "" {
		t.Fatal("missing preview")
	}
	if err := p.history.catalog.SetReaders("c_fixture001", nil); err != nil {
		t.Fatal(err)
	}
	p.streams.previews.publish(webOwner, streamSID, "r_fixture001", 3, "private")
	if f := readWire(t, in); f.kind != "stream_error" || strings.Contains(f.data, "private") {
		t.Fatal("preview sent after grant revoked")
	}
}
