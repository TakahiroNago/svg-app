//go:build integration

// Runs against a live stack: docker compose up -d, then
//
//	API_URL=http://localhost:8080 go test -tags integration ./test/integration
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	svgconvv1 "github.com/TakahiroNago/svg-app/api/gen/svgconv/v1"
)

func apiURL() string {
	if v := os.Getenv("API_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:8080"
}

// Left half red, right half blue; same fixture as svg-app/tests/wasm.test.mjs.
func twoColorPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x < w/2 {
				img.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
			} else {
				img.SetNRGBA(x, y, color.NRGBA{B: 255, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func post(t *testing.T, file []byte, fields map[string]string) (*http.Response, []byte) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "in.png")
	_, _ = part.Write(file)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	_ = mw.Close()

	req, _ := http.NewRequest(http.MethodPost, apiURL()+"/api/v1/convert", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func TestHealth(t *testing.T) {
	resp, err := http.Get(apiURL() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestConvertThroughEngine(t *testing.T) {
	resp, data := post(t, twoColorPNG(t, 32, 16), map[string]string{"colors": "2"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, data)
	}
	var got struct {
		SVG          string `json:"svg"`
		ContourCount int    `json:"contourCount"`
		Palette      []struct {
			Hex  string `json:"hex"`
			Area int    `json:"area"`
		} `json:"palette"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.SVG, "<svg") {
		t.Fatalf("no svg in response: %s", data)
	}
	// RGBA red must stay red (not swapped to blue).
	for _, want := range []string{"#ff0000", "#0000ff"} {
		if !strings.Contains(strings.ToLower(got.SVG), want) {
			t.Errorf("svg is missing %s", want)
		}
	}
	if len(got.Palette) != 2 || got.ContourCount == 0 {
		t.Errorf("unexpected palette/contours: %+v", got)
	}
}

func TestConvertBoundaryAndKeptColors(t *testing.T) {
	file := twoColorPNG(t, 32, 16)
	resp, data := post(t, file, map[string]string{"colors": "2", "boundary": "true"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `fill=\"none\"`) {
		t.Fatalf("boundary mode: %d %s", resp.StatusCode, data)
	}

	// Keeping only the largest palette entry must drop the other region.
	resp, data = post(t, file, map[string]string{"colors": "2"})
	var full struct {
		Palette []struct {
			Index int `json:"index"`
		} `json:"palette"`
	}
	if err := json.Unmarshal(data, &full); err != nil || len(full.Palette) != 2 {
		t.Fatalf("palette: %v %s", err, data)
	}
	resp, data = post(t, file, map[string]string{
		"colors": "2", "kept_colors": strconv.Itoa(full.Palette[0].Index),
	})
	var kept struct {
		SVG string `json:"svg"`
	}
	if err := json.Unmarshal(data, &kept); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || strings.Count(kept.SVG, "<path") != 1 {
		t.Fatalf("kept colors: %d %s", resp.StatusCode, data)
	}
}

// Random pixels from a small palette: compresses well but yields a very large SVG.
func ditheredRGBA(w, h, colors int) []byte {
	r := rand.New(rand.NewSource(12345))
	rgba := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		p := r.Intn(colors)
		rgba[i*4], rgba[i*4+1], rgba[i*4+2], rgba[i*4+3] = byte((p&1)*255), byte((p>>1&1)*255), byte((p>>2&1)*255), 255
	}
	return rgba
}

func encodeRGBA(t *testing.T, rgba []byte, w, h int) []byte {
	t.Helper()
	img := &image.NRGBA{Pix: rgba, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func postSlow(file []byte, colors string) (int, http.Header, []byte, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "in.png")
	_, _ = part.Write(file)
	_ = mw.WriteField("colors", colors)
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, apiURL()+"/api/v1/convert", &body)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := (&http.Client{Timeout: 180 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data, err
}

// Skipped when the stack runs with a lowered SVG cap (see TestOversizedSVGIsReported).
func skipIfCapped(t *testing.T) {
	t.Helper()
	if os.Getenv("SVG_CAP_ACTIVE") != "" {
		t.Skip("stack runs with a lowered SVG cap")
	}
}

func TestMaxPixelsWithSVGOver80MiB(t *testing.T) {
	skipIfCapped(t)
	file := encodeRGBA(t, ditheredRGBA(3000, 3000, 8), 3000, 3000)
	code, _, data, err := postSlow(file, "8")
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusOK {
		t.Fatalf("status %d: %.200s", code, data)
	}
	var got struct {
		SVG string `json:"svg"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.SVG) <= 80*1024*1024 {
		t.Fatalf("SVG is %d bytes; the fixture must exceed the old 80 MiB gRPC limit", len(got.SVG))
	}
}

func TestOverMaxPixelsIsRejected(t *testing.T) {
	file := encodeRGBA(t, make([]byte, 3001*3000*4), 3001, 3000)
	code, _, data, err := postSlow(file, "8")
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d: %.200s", code, data)
	}
}

// Runs against a stack started with SVG_MAX_SVG_BYTES lowered; SVG_CAP_ACTIVE turns it on.
func TestOversizedSVGIsReported(t *testing.T) {
	if os.Getenv("SVG_CAP_ACTIVE") == "" {
		t.Skip("needs a stack started with SVG_MAX_SVG_BYTES; see scripts/integration-test.sh")
	}
	file := encodeRGBA(t, ditheredRGBA(1000, 1000, 8), 1000, 1000)
	var code int
	var data []byte
	// The API reconnects to the restarted engine lazily.
	for range 10 {
		var err error
		code, _, data, err = postSlow(file, "8")
		if err != nil {
			t.Fatal(err)
		}
		if code != http.StatusServiceUnavailable {
			break
		}
		time.Sleep(time.Second)
	}
	if code != http.StatusInsufficientStorage {
		t.Fatalf("status %d, want 507: %.200s", code, data)
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &body); err != nil || !strings.Contains(body.Error, "too large") {
		t.Fatalf("body %.200s: %v", data, err)
	}
	// A small result under the same cap still converts.
	if resp, small := post(t, twoColorPNG(t, 32, 16), map[string]string{"colors": "2"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("small image: status %d: %s", resp.StatusCode, small)
	}
}

// Sends more requests at once than any sane limit and expects both outcomes.
func TestAPIConcurrencyLimit(t *testing.T) {
	skipIfCapped(t)
	file := encodeRGBA(t, ditheredRGBA(1500, 1500, 8), 1500, 1500)
	const requests = 6
	codes := make([]int, requests)
	headers := make([]http.Header, requests)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			codes[i], headers[i], _, err = postSlow(file, "8")
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	ok, busy := 0, 0
	for i, code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusTooManyRequests:
			busy++
			if headers[i].Get("Retry-After") == "" {
				t.Error("429 must carry Retry-After")
			}
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	if ok == 0 || busy == 0 {
		t.Fatalf("got %d OK and %d busy of %v; want both", ok, busy, codes)
	}
}

func TestEngineConcurrencyLimit(t *testing.T) {
	skipIfCapped(t)
	addr := os.Getenv("ENGINE_ADDR")
	if addr == "" {
		addr = "localhost:50051"
	}
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallSendMsgSize(80<<20), grpc.MaxCallRecvMsgSize(160<<20)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := svgconvv1.NewSvgConverterServiceClient(conn)
	rgba := ditheredRGBA(1500, 1500, 8)

	const requests = 6
	results := make([]codes.Code, requests)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			_, err := client.Convert(ctx, &svgconvv1.ConvertRequest{
				Image:      &svgconvv1.Image{Rgba: rgba, Width: 1500, Height: 1500},
				ColorCount: 8,
			})
			results[i] = status.Code(err)
		}()
	}
	wg.Wait()
	ok, busy := 0, 0
	for _, c := range results {
		switch c {
		case codes.OK:
			ok++
		case codes.ResourceExhausted:
			busy++
		default:
			t.Errorf("unexpected code %v", c)
		}
	}
	if ok == 0 || busy == 0 {
		t.Fatalf("got %d OK and %d busy of %v; want both", ok, busy, results)
	}
}

func TestInvalidInputIsRejectedByAPI(t *testing.T) {
	resp, _ := post(t, []byte("not an image"), nil)
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
