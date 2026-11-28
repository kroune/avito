package submit

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MaxUpload is the contest's per-request upload limit (15 MiB).
const MaxUpload = 15 * 1024 * 1024

const zipFilename = "countertests.zip"

var zipTimestamp = time.Date(1980, time.January, 1, 0, 0, 0, 0, time.UTC)

type inputFile struct {
	name     string
	pair     string
	sha256   string
	data     []byte
	task     string
	solution string
}

type batch struct {
	files    []inputFile
	payload  []byte
	filename string
}

func readInputs(dir string) ([]inputFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read input directory: %w", err)
	}
	files := make([]inputFile, 0, len(entries))
	for _, dirEntry := range entries {
		if dirEntry.IsDir() || filepath.Ext(dirEntry.Name()) != ".in" {
			continue
		}
		info, err := dirEntry.Info()
		if err != nil {
			return nil, fmt.Errorf("inspect input %q: %w", dirEntry.Name(), err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		name := dirEntry.Name()
		stem := strings.TrimSuffix(name, ".in")
		task, solution, ok := strings.Cut(stem, "-")
		if !ok || task == "" || solution == "" {
			return nil, fmt.Errorf("input %q: filename must be task-solution.in", name)
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("read input %q: %w", name, err)
		}
		if len(raw) > MaxUpload {
			return nil, fmt.Errorf("input %q exceeds 15 MiB", name)
		}
		digest := sha256.Sum256(raw)
		files = append(files, inputFile{
			name: name, pair: task + "-" + solution, sha256: hex.EncodeToString(digest[:]),
			data: raw, task: task, solution: solution,
		})
	}
	sort.Slice(files, func(i, j int) bool {
		if c := naturalCompare(files[i].task, files[j].task); c != 0 {
			return c < 0
		}
		if c := naturalCompare(files[i].solution, files[j].solution); c != 0 {
			return c < 0
		}
		return files[i].name < files[j].name
	})
	return files, nil
}

// naturalCompare follows submit_one.py's numeric task/solution ordering while
// still giving non-numeric labels a deterministic order.
func naturalCompare(a, b string) int {
	ai, aerr := strconv.ParseUint(a, 10, 64)
	bi, berr := strconv.ParseUint(b, 10, 64)
	if aerr == nil && berr == nil && ai != bi {
		if ai < bi {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func planBatches(files []inputFile) ([]batch, error) {
	var batches []batch
	var current batch
	flush := func() {
		if len(current.files) != 0 {
			batches = append(batches, current)
			current = batch{}
		}
	}
	for _, file := range files {
		if len(file.data) > MaxUpload {
			return nil, fmt.Errorf("input %q exceeds 15 MiB", file.name)
		}
		if len(current.files) == 0 {
			current = batch{files: []inputFile{file}, payload: file.data, filename: file.name}
			continue
		}
		candidateFiles := append(append([]inputFile(nil), current.files...), file)
		payload, filename, err := makePayload(candidateFiles)
		if err != nil {
			return nil, err
		}
		if len(payload) > MaxUpload {
			flush()
			current = batch{files: []inputFile{file}, payload: file.data, filename: file.name}
			continue
		}
		current = batch{files: candidateFiles, payload: payload, filename: filename}
	}
	flush()
	return batches, nil
}

func makePayload(files []inputFile) ([]byte, string, error) {
	if len(files) == 0 {
		return nil, "", fmt.Errorf("cannot make an empty submission")
	}
	if len(files) == 1 {
		if len(files[0].data) > MaxUpload {
			return nil, "", fmt.Errorf("input %q exceeds 15 MiB", files[0].name)
		}
		return files[0].data, files[0].name, nil
	}
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	for _, file := range files {
		header := &zip.FileHeader{
			Name:     file.name,
			Method:   zip.Deflate,
			Modified: zipTimestamp,
		}
		header.SetMode(0o600)
		writer, err := archive.CreateHeader(header)
		if err != nil {
			_ = archive.Close()
			return nil, "", fmt.Errorf("create ZIP entry %q: %w", file.name, err)
		}
		if _, err := writer.Write(file.data); err != nil {
			_ = archive.Close()
			return nil, "", fmt.Errorf("write ZIP entry %q: %w", file.name, err)
		}
	}
	if err := archive.Close(); err != nil {
		return nil, "", fmt.Errorf("finish ZIP: %w", err)
	}
	if buffer.Len() > MaxUpload {
		// planBatches uses an oversized candidate as a signal to flush the
		// preceding batch, so this is not itself an error.
		return buffer.Bytes(), zipFilename, nil
	}
	return buffer.Bytes(), zipFilename, nil
}

// idempotencyKey is the same deterministic UUID derivation as submit_one.py.
// The token participates in the digest but neither it nor the digest input is
// written to state. Repeating an ambiguous request uses the identical key.
func idempotencyKey(token string, files []inputFile) string {
	digest := sha256.New()
	_, _ = digest.Write([]byte(token))
	for _, file := range files {
		_, _ = digest.Write([]byte{0})
		_, _ = digest.Write([]byte(file.name))
		_, _ = digest.Write([]byte{0})
		contentDigest := sha256.Sum256(file.data)
		_, _ = digest.Write(contentDigest[:])
	}
	sum := digest.Sum(nil)
	hexSum := hex.EncodeToString(sum[:16])
	return hexSum[0:8] + "-" + hexSum[8:12] + "-" + hexSum[12:16] + "-" + hexSum[16:20] + "-" + hexSum[20:32]
}
