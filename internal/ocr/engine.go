package ocr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	commandTimeout  = 2 * time.Minute
	imageTimeBudget = 70 * time.Second
	maxOCRPasses    = 11
	goodConfidence  = 82.0
	goodWords       = 3
	minWordConf     = 30.0
	readableConf    = 55.0
	doubtfulConf    = 60.0
	strictWordConf  = 70.0
	maxRawPixels    = 12_000_000
	upscaleTarget   = 2000
	maxSide         = 3200
	minImageSide    = 24
)

var osdRotate = regexp.MustCompile(`(?m)^Rotate:\s*(\d+)`)

type runner func(ctx context.Context, name string, args ...string) ([]byte, error)

type engine struct {
	tempDir   string
	langs     string
	run       runner
	once      sync.Once
	primary   string
	available string
}

type ocrResult struct {
	Text       string
	Confidence float64
	Words      int
	score      float64
	strict     []string
}

func (r ocrResult) trusted() ocrResult {
	if r.Confidence < doubtfulConf {
		r.Text, r.Words = strings.Join(r.strict, " "), len(r.strict)
	}
	return r
}

func (r ocrResult) good() bool { return r.Words >= goodWords && r.Confidence >= goodConfidence }

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT=1", "MAGICK_THREAD_LIMIT=1")
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 500 {
			detail = detail[:500]
		}
		return nil, fmt.Errorf("%s: %w (%s)", name, err, detail)
	}
	return stdout.Bytes(), nil
}

func (e *engine) languages(ctx context.Context) (string, string) {
	e.once.Do(func() {
		installed := map[string]bool{}
		if out, err := e.run(ctx, "tesseract", "--list-langs"); err == nil {
			for _, line := range strings.Fields(string(out)) {
				installed[line] = true
			}
		}
		var usable []string
		for _, lang := range strings.Split(e.langs, "+") {
			if lang != "" && (len(installed) == 0 || installed[lang]) {
				usable = append(usable, lang)
			}
		}
		if len(usable) == 0 {
			usable = []string{"eng"}
		}
		e.available, e.primary = strings.Join(usable, "+"), usable[0]
	})
	return e.primary, e.available
}

func (e *engine) tesseract(ctx context.Context, path, langs, psm string) (ocrResult, error) {
	out, err := e.run(ctx, "tesseract", path, "stdout", "--oem", "1", "--psm", psm, "-l", langs, "-c", "tessedit_create_tsv=1")
	if err != nil {
		return ocrResult{}, err
	}
	return parseTSV(string(out)), nil
}

func parseTSV(tsv string) ocrResult {
	var text strings.Builder
	var result ocrResult
	var lastLine, lastBlock string
	var weight, confidence float64
	for _, row := range strings.Split(tsv, "\n") {
		fields := strings.SplitN(strings.TrimRight(row, "\r"), "\t", 12)
		if len(fields) != 12 || fields[0] != "5" {
			continue
		}
		word := strings.TrimSpace(fields[11])
		conf, err := strconv.ParseFloat(fields[10], 64)
		if err != nil || word == "" || conf < minWordConf {
			continue
		}
		letters := 0
		for _, r := range word {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
				letters++
			}
		}
		if letters < 2 && conf < readableConf {
			continue
		}
		block, line := fields[2], strings.Join(fields[2:5], "/")
		switch {
		case text.Len() == 0:
		case block != lastBlock:
			text.WriteString("\n\n")
		case line != lastLine:
			text.WriteByte('\n')
		default:
			text.WriteByte(' ')
		}
		lastBlock, lastLine = block, line
		text.WriteString(word)
		if letters == 0 {
			continue
		}
		if letters >= 2 {
			result.Words++
		}
		size := float64(min(letters, 10))
		weight += size
		confidence += size * conf
		if letters >= 3 && conf >= strictWordConf {
			result.strict = append(result.strict, word)
		}
		if letters >= 3 && conf >= readableConf {
			result.score += size * conf / 100
		}
	}
	result.Text = text.String()
	if weight > 0 {
		result.Confidence = confidence / weight
		result.score *= result.Confidence / 100
	}
	return result
}

type passes struct {
	ctx   context.Context
	e     *engine
	best  ocrResult
	count int
	ran   bool
	err   error
	tried map[string]bool
}

func (p *passes) try(path, langs, psm string) ocrResult {
	key := path + "|" + langs + "|" + psm
	if p.tried[key] {
		return ocrResult{}
	}
	p.tried[key] = true
	if p.count >= maxOCRPasses || p.ctx.Err() != nil {
		return ocrResult{}
	}
	p.count++
	result, err := p.e.tesseract(p.ctx, path, langs, psm)
	if err != nil {
		p.err = err
		return ocrResult{}
	}
	p.ran = true
	if result.score > p.best.score {
		p.best = result
	}
	return result
}

func (e *engine) recognize(ctx context.Context, path string) (ocrResult, error) {
	primary, all := e.languages(ctx)
	budget, cancel := context.WithTimeout(ctx, imageTimeBudget)
	defer cancel()
	p := &passes{ctx: budget, e: e, tried: map[string]bool{}}
	width, height := e.dimensions(budget, path)
	if width > 0 && (width < minImageSide || height < minImageSide) {
		return ocrResult{}, nil
	}
	if width*height <= maxRawPixels {
		p.try(path, primary, "6")
	}
	if !p.best.good() {
		e.enhanced(p, path, width, height, primary, all)
	}
	if ctx.Err() != nil {
		return ocrResult{}, ctx.Err()
	}
	if !p.ran {
		return ocrResult{}, errors.Join(errors.New("no OCR pass succeeded"), p.err)
	}
	return p.best.trusted(), nil
}

func (e *engine) enhanced(p *passes, path string, width, height int, primary, all string) {
	dir, err := os.MkdirTemp(e.tempDir, "ocr-*")
	if err != nil {
		p.err = err
		return
	}
	defer os.RemoveAll(dir)
	dark := e.isDark(p.ctx, path)
	base, bestScore := "", -1.0
	for _, flatten := range []bool{true, false} {
		out := filepath.Join(dir, fmt.Sprintf("flat-%t.png", flatten))
		if err := e.enhance(p.ctx, path, out, width, height, dark, flatten); err != nil {
			p.err = err
			continue
		}
		if result := p.try(out, primary, "6"); result.score > bestScore {
			base, bestScore = out, result.score
		}
		if p.best.good() {
			return
		}
	}
	if base == "" {
		p.try(path, all, "3")
		return
	}
	if upright := e.rotate(p, base, dir, primary, all); upright != "" {
		base = upright
	}
	for _, attempt := range [][2]string{{all, "6"}, {primary, "11"}, {all, "3"}} {
		if p.best.good() {
			return
		}
		p.try(base, attempt[0], attempt[1])
	}
}

func (e *engine) rotate(p *passes, clean, dir, primary, all string) string {
	turn := func(degrees string) string {
		out := filepath.Join(dir, "turn"+degrees+".png")
		if _, err := e.magick(p.ctx, clean, "-rotate", degrees, out); err != nil {
			return ""
		}
		return out
	}
	if out, err := e.run(p.ctx, "tesseract", clean, "stdout", "--psm", "0"); err == nil {
		if found := osdRotate.FindSubmatch(out); len(found) == 2 && string(found[1]) != "0" {
			before := p.best.score
			if upright := turn(string(found[1])); upright != "" {
				if result := p.try(upright, primary, "6"); result.score > before {
					return upright
				}
			}
		}
	}
	if p.best.score > 0 && p.best.Confidence >= 60 {
		return ""
	}
	if all != primary {
		if p.try(clean, all, "6"); p.best.good() {
			return ""
		}
	}
	chosen := ""
	for _, degrees := range []string{"90", "270", "180"} {
		before := p.best.score
		upright := turn(degrees)
		if upright == "" {
			continue
		}
		if result := p.try(upright, primary, "6"); result.score > before {
			chosen = upright
			if p.best.good() {
				break
			}
		}
	}
	return chosen
}

func (e *engine) magick(ctx context.Context, args ...string) ([]byte, error) {
	limits := []string{"-limit", "memory", "128MiB", "-limit", "map", "256MiB", "-limit", "thread", "1"}
	return e.run(ctx, "convert", append(limits, args...)...)
}

func (e *engine) dimensions(ctx context.Context, path string) (int, int) {
	out, err := e.run(ctx, "identify", "-ping", "-format", "%w %h\n", path+"[0]")
	if err != nil {
		return 0, 0
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return 0, 0
	}
	width, _ := strconv.Atoi(fields[0])
	height, _ := strconv.Atoi(fields[1])
	return width, height
}

func (e *engine) enhance(ctx context.Context, path, out string, width, height int, dark, flatten bool) error {
	smooth := 1.0
	var args []string
	if max(width, height) > maxSide {
		args = append(args, "-define", fmt.Sprintf("jpeg:size=%dx%d", maxSide, maxSide))
	}
	args = append(args, path+"[0]", "-auto-orient", "-background", "white", "-alpha", "remove", "-colorspace", "Gray")
	if longest := max(width, height); longest > maxSide {
		args = append(args, "-resize", fmt.Sprintf("%dx%d", maxSide, maxSide))
	} else if longest > 0 && longest < upscaleTarget {
		factor := min(upscaleTarget*100/longest, 400)
		smooth = max(smooth, float64(factor)/100)
		args = append(args, "-resize", fmt.Sprintf("%d%%", factor))
	}
	if dark {
		args = append(args, "-negate")
	}
	args = append(args, "-normalize", "-deskew", "40%", "+repage")
	if flatten {
		args = append(args, "(", "+clone", "-blur", "0x40", ")", "-compose", "Divide_Src", "-composite", "-compose", "Over", "-blur", fmt.Sprintf("0x%.1f", smooth), "-contrast-stretch", "2%x40%")
	} else {
		args = append(args, "-sharpen", "0x1")
	}
	args = append(args, "-bordercolor", "white", "-border", "20", out)
	_, err := e.magick(ctx, args...)
	return err
}

func (e *engine) isDark(ctx context.Context, path string) bool {
	out, err := e.magick(ctx, "-define", "jpeg:size=400x400", path+"[0]", "-colorspace", "Gray", "-resize", "200x200", "-normalize", "-format", "%[fx:mean]", "info:")
	if err != nil {
		return false
	}
	mean, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return err == nil && mean < 0.4
}

func garbled(text string) bool {
	visible, readable := 0, 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		visible++
		if (unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)) && r != utf8.RuneError {
			readable++
		}
	}
	return visible > 0 && readable*2 < visible
}
