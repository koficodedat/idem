package service

import "testing"

func TestBinaryOfReadsWhatInstallWrote(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		p := Platform{GOOS: goos, Home: "/home/alpha", UID: 501}
		data, err := p.Render(FileOptions{Binary: "/opt/homebrew/bin/idem", LogPath: "/home/alpha/hub.log"})
		if err != nil {
			t.Fatal(err)
		}
		got, ok := BinaryOf(data)
		if !ok || got != "/opt/homebrew/bin/idem" {
			t.Errorf("%s: got %q, %v", goos, got, ok)
		}
	}
}

func TestBinaryOfUnescapesAndRefusesJunk(t *testing.T) {
	data, err := Plist(FileOptions{Binary: "/opt/a&b/idem", LogPath: "/x"})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := BinaryOf(data); !ok || got != "/opt/a&b/idem" {
		t.Errorf("got %q, %v", got, ok)
	}
	for _, junk := range []string{"", "not a service file", "<plist></plist>", "[Service]\nRestart=always\n"} {
		if got, ok := BinaryOf([]byte(junk)); ok {
			t.Errorf("%q gave %q", junk, got)
		}
	}
}
