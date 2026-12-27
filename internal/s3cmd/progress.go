package s3cmd

import (
	"fmt"
	"strconv"
	"sync"
	"time"
)

type labels struct{ action, source, destination, extra string }

// progress is the carriage return style progress meter. A nil progress is
// valid and shows nothing.
type progress struct {
	mu                      sync.Mutex
	total, initial, current int64
	start, now, lastDisplay time.Time
}

func newProgress(l labels, total int64) *progress {
	if !cfg.ProgressMeter {
		return nil
	}
	writeOut(fmt.Sprintf("%s: '%s' -> '%s'  %s\n", l.action, l.source, l.destination, l.extra))
	n := time.Now()
	return &progress{total: total, start: n, now: n}
}

func (p *progress) reset(total, position int64) {
	if p != nil {
		p.total, p.initial, p.current = total, position, position
	}
}

func (p *progress) add(delta int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current += delta
	p.now = time.Now()
	if p.now.Sub(p.lastDisplay) > time.Second {
		p.lastDisplay = p.now
		p.display("")
	}
}

func (p *progress) done(msg string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.display("  " + msg + "\n")
}

func (p *progress) display(suffix string) {
	elapsed := p.now.Sub(p.start).Seconds()
	speed, coeff := 0.0, ""
	if elapsed > 0 {
		speed, coeff = formatSize(float64(p.current-p.initial) / elapsed)
	}
	percent := int64(0)
	if p.total != 0 {
		percent = p.current * 100 / p.total
	}
	tot := strconv.FormatInt(p.total, 10)
	writeOut(
		fmt.Sprintf(
			"\r %*d of %s   %3d%% in %4ds  %7.2f %sB/s%s",
			len(tot),
			p.current,
			tot,
			percent,
			int(elapsed),
			speed,
			coeff,
			suffix,
		),
	)
}

// statsInfo collects the totals shown by --stats. Negative means unknown.
type statsInfo struct {
	files, size, filesTransferred, sizeTransferred, filesCopied, sizeCopied, filesDeleted, sizeDeleted int64
}

func newStats() *statsInfo { return &statsInfo{-1, -1, -1, -1, -1, -1, -1, -1} }

func (s *statsInfo) String() string {
	out := ""
	add := func(label string, n, size int64) {
		out += fmt.Sprintf("\nStats: %s: %d", label, n)
		if size >= 0 {
			out += fmt.Sprintf(" (%d bytes) ", size)
		}
	}
	if s.files >= 0 {
		add("Number of files", s.files, s.size)
	}
	if s.filesTransferred > 0 {
		add("Number of files transferred", s.filesTransferred, s.sizeTransferred)
	}
	if s.filesCopied > 0 {
		add("Number of files copied", s.filesCopied, s.sizeCopied)
	}
	if s.filesDeleted > 0 {
		add("Number of files deleted", s.filesDeleted, s.sizeDeleted)
	}
	return out
}
