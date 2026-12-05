package main

import "testing"

func TestCmdLineFor(t *testing.T) {
	got, err := cmdLineFor(`C:\Program Files\Kopia-Image\kopia.exe`, []string{
		"image", "recovery-media", "create",
		`--config-file`, `C:\Users\A&B\AppData\Roaming\kopia\repository.config`,
		`--iso`, `D:\media\x&calc&y (1).iso`,
		`--folder`, `D:\out dir\`,
	})
	if err != nil {
		t.Fatal(err)
	}

	want := `/k ""C:\Program Files\Kopia-Image\kopia.exe" "image" "recovery-media" "create" ` +
		`"--config-file" "C:\Users\A&B\AppData\Roaming\kopia\repository.config" ` +
		`"--iso" "D:\media\x&calc&y (1).iso" "--folder" "D:\out dir\\""`
	if got != want {
		t.Fatalf("got\n%v\nwant\n%v", got, want)
	}

	for _, bad := range []string{`C:\%PATH%\x.iso`, `x!y`, `a"b`, "a\nb"} {
		if _, err := cmdLineFor("kopia.exe", []string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
