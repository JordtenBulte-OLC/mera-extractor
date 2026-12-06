// internal/api/images.go
package api

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
)

// ---------------------------------------------------------------------------
// Image collections: metadata only
// ---------------------------------------------------------------------------
//
// `mxcli describe imagecollection` embeds every image of the collection as
// base64, one line per image:
//
//	image POST_2 ( Data: '/9j/4AAQSkZJRgABAQAAAQABAAD/2wCE...' )
//
// A real collection of 15 images rendered 387 KB of MDL (2026-12-06, Team
// Server test app), all of it unreviewable bytes, and enough to dominate a
// batch's token budget. summarizeImageCollection keeps only the images the
// diff names as changed, and replaces each one's data with its format and
// size, computed from the data before it is dropped. mx diff's own
// structuralDelta for the unit already carries the rest of the metadata
// (Added/Modified/Deleted, name, "Image format"), and never the bytes
// ("System.Byte[]").

// imageLine matches one image line of the MDL. The name is bare or quoted
// ("combobox" is quoted in real output, being a keyword).
var imageLine = regexp.MustCompile(`^\s*image\s+("[^"]+"|\S+)\s*\(`)

// imageData matches the Data attribute and its base64 payload.
var imageData = regexp.MustCompile(`Data:\s*'([A-Za-z0-9+/=]*)'`)

// longBase64 is the safety net: any quoted base64-looking run this long is
// image data no matter where it appears. It keeps bytes out of the payload
// even if a future mxcli changes the line format and imageLine stops
// matching.
var longBase64 = regexp.MustCompile(`'[A-Za-z0-9+/=]{200,}'`)

// changedImages reads the images a collection's structuralDelta names, e.g.
// "Image 'POST_2'". The base side uses an image's old name when the diff
// shows a rename.
func changedImages(delta []byte) (base, head map[string]bool) {
	base, head = map[string]bool{}, map[string]bool{}
	entries, err := parseChangeDetails(delta)
	if err != nil {
		return base, head
	}
	for _, e := range entries {
		kind, name, ok := splitDescription(e.ChangeDescription)
		if !ok || kind != "Image" {
			continue
		}
		head[name] = true
		base[name] = true
		if old, renamed := renamedFrom(e); renamed {
			delete(base, name)
			base[old] = true
		}
	}
	return base, head
}

// summarizeImageCollection rewrites one side's MDL. With all set (a
// collection that was added or deleted as a whole) every image is a change
// and every image line is kept; otherwise only the lines named in keep.
func summarizeImageCollection(mdl string, keep map[string]bool, all bool) string {
	lines := strings.Split(mdl, "\n")
	out := make([]string, 0, len(lines)+1)
	omitted := 0
	closing := -1
	for _, line := range lines {
		if m := imageLine.FindStringSubmatch(line); m != nil {
			name := strings.Trim(m[1], `"`)
			if !all && !keep[name] {
				omitted++
				continue
			}
			line = imageData.ReplaceAllStringFunc(line, func(d string) string {
				return "Data: " + describeImageData(imageData.FindStringSubmatch(d)[1])
			})
		}
		if strings.TrimSpace(line) == "};" {
			closing = len(out)
		}
		out = append(out, line)
	}
	if omitted > 0 {
		note := fmt.Sprintf("  -- %d unchanged image(s) omitted", omitted)
		if closing >= 0 {
			out = append(out[:closing], append([]string{note}, out[closing:]...)...)
		} else {
			out = append(out, note)
		}
	}
	result := strings.Join(out, "\n")
	return longBase64.ReplaceAllStringFunc(result, func(s string) string {
		return describeImageData(strings.Trim(s, "'"))
	})
}

// describeImageData turns a base64 payload into "<png, 12,345 bytes, data
// omitted>", the format sniffed from the file's own magic bytes.
func describeImageData(b64 string) string {
	size := len(b64) / 4 * 3
	size -= strings.Count(b64[max(0, len(b64)-2):], "=")
	return fmt.Sprintf("<%s, %s bytes, data omitted>", sniffImageFormat(b64), groupThousands(size))
}

func sniffImageFormat(b64 string) string {
	head, err := base64.StdEncoding.DecodeString(b64[:min(len(b64), 24)/4*4])
	if err != nil {
		return "image"
	}
	s := string(head)
	switch {
	case strings.HasPrefix(s, "\x89PNG"):
		return "png"
	case strings.HasPrefix(s, "\xff\xd8\xff"):
		return "jpeg"
	case strings.HasPrefix(s, "GIF8"):
		return "gif"
	case strings.HasPrefix(s, "RIFF") && len(s) >= 12 && s[8:12] == "WEBP":
		return "webp"
	case strings.HasPrefix(s, "\x00\x00\x01\x00"):
		return "ico"
	case strings.HasPrefix(s, "<svg"), strings.HasPrefix(s, "<?xml"):
		return "svg"
	}
	return "image"
}

func groupThousands(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
