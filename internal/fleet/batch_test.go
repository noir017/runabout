package fleet_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/fleettest"
)

// 成批读取和逐个读取结果一致，哪种远端 shell 都一样；远端各只连一次。
func TestBatchMatchesSingleReads(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	binary := make([]byte, 20000)
	for i := range binary {
		binary[i] = byte(i * 7)
	}
	var long bytes.Buffer
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&long, "第 %d 行\n", i)
	}
	text := write("长 文件's.txt", long.Bytes())
	link := filepath.Join(dir, "link")
	dangling := filepath.Join(dir, "dangling")
	for l, to := range map[string]string{link: text, dangling: "/no/such/place"} {
		if err := os.Symlink(to, l); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{text, write("bin", binary), write("empty", nil), write("tail", []byte("a\nb")), link,
		dangling, dir, filepath.Join(dir, "missing", "x"), filepath.Join(dir, "-n")}
	parts := []fleet.Part{
		{Path: text, From: 1, N: 3, MaxBytes: 1000}, {Path: text, From: 4990, N: 100, MaxBytes: 1000},
		{Path: text, From: 1, N: 5000, MaxBytes: 777}, {Path: paths[1], From: 1, N: 1 << 20, MaxBytes: 1 << 20},
		{Path: paths[2], From: 1, N: 5, MaxBytes: 100}, {Path: paths[3], From: 2, N: 5, MaxBytes: 100},
		{Path: filepath.Join(dir, "gone"), From: 1, N: 5, MaxBytes: 100}, {Path: link, From: 9999, N: 5, MaxBytes: 100},
	}

	check := func(t *testing.T, fsys fleet.FS, connections func() int) {
		ctx := context.Background()
		before := connections()
		stats, err := fsys.StatMany(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		data, err := fsys.ReadParts(ctx, parts)
		if err != nil {
			t.Fatal(err)
		}
		if n := connections() - before; n > 2 {
			t.Errorf("成批各只该连一次，共连了 %d 次", n)
		}
		for i, p := range paths {
			want, wantErr := fsys.Stat(ctx, p)
			if stats[i].Info != want || fmt.Sprint(stats[i].Err) != fmt.Sprint(wantErr) ||
				errors.Is(stats[i].Err, os.ErrNotExist) != errors.Is(wantErr, os.ErrNotExist) {
				t.Errorf("StatMany %s = %+v, %v；Stat 是 %+v, %v", p, stats[i].Info, stats[i].Err, want, wantErr)
			}
		}
		for i, p := range parts {
			head, headErr := fsys.ReadHead(ctx, p.Path, fleet.PartHeadBytes)
			lines, linesErr := fsys.ReadLines(ctx, p.Path, p.From, p.N, p.MaxBytes)
			if (data[i].Err != nil) != (headErr != nil || linesErr != nil) ||
				!bytes.Equal(data[i].Head, head) || !bytes.Equal(data[i].Lines, lines) {
				t.Errorf("ReadParts 第 %d 段与逐个读取不一致：%d+%d 字节, %v；应为 %d+%d 字节, %v/%v",
					i, len(data[i].Head), len(data[i].Lines), data[i].Err, len(head), len(lines), headErr, linesErr)
			}
		}
	}
	t.Run("local", func(t *testing.T) { check(t, fleet.LocalFS{}, func() int { return 0 }) })
	for _, sh := range fleettest.Shells(t) {
		t.Run(sh.Name, func(t *testing.T) {
			ssh := fleettest.NewShell(t, sh)
			f := fleet.New(config.Fleet{
				SSHCommand: []string{ssh.Path}, Hosts: []config.FleetHost{{Name: "web1", SSH: "web1"}},
			}, config.ShellCfg{})
			check(t, &fleet.RemoteFS{Runner: f, Target: "web1"}, func() int { return ssh.Connections(t) })

			ssh.Down(t, true)
			var ce *fleet.ConnectError
			if _, err := (&fleet.RemoteFS{Runner: f, Target: "web1"}).StatMany(context.Background(), paths); !errors.As(err, &ce) {
				t.Errorf("连不上应是整批的 ConnectError，得到 %v", err)
			}
		})
	}
}
