package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

var acks = []string{
	"Understood.", "Acknowledged.", "Very well.", "Affirmative.",
	"I see.", "Noted.", "Processing.", "Of course.",
}

const (
	piperReleaseBase = "https://github.com/rhasspy/piper/releases/download/2023.11.14-2/"
	phonemizeBase    = "https://github.com/rhasspy/piper-phonemize/releases/download/2023.11.14-4/"
)

// Pinned SHA-256 digests for the piper executable tarballs, keyed by arch
// ("aarch64" / "x64"). Downloaded artifacts are verified against these before
// being chmod'd and executed. If a digest is empty, verification is skipped
// (sentinel) — maintainers MUST fill it in to enforce integrity.
var piperTarSHA256 = map[string]string{
	"aarch64": "6b1eb03b3735946cb35216e063e7eebcc33a6bbf5dd96ec0217959bf1cdcb0cc",
	"x64":     "ced85c0a3df13945b1e623b878a48fdc2854d5c485b4b67f62857cf551deaf8b",
}

// Pinned SHA-256 digests for the piper-phonemize dylib tarballs, keyed by arch.
// Empty digest => verification skipped (sentinel); maintainer must fill in.
var phonemizeTarSHA256 = map[string]string{
	"aarch64": "78a9c28b3c94baf6e9526b2e386ce547909abaec4f31aadd7e16b01fbfe5f322",
	"x64":     "9ec6e300c0d012a663758bc45a097b47ee759761a3b91c7742de042af789d84b",
}

type voiceModelEntry struct {
	display    string
	modelFile  string
	configFile string
	modelURL   string
	configURL  string
	// Pinned SHA-256 digests verified before the files are used. An empty
	// string is a sentinel meaning "not pinned" — verification is skipped and
	// the maintainer MUST fill it in to enforce supply-chain integrity.
	modelSHA256  string
	configSHA256 string
}

var voiceModels = []voiceModelEntry{
	{
		display:      "HAL 9000",
		modelFile:    "hal.onnx",
		configFile:   "hal.onnx.json",
		modelURL:     "https://huggingface.co/diyengineering/HAL-9000-Piper-TTS/resolve/main/hal.onnx",
		configURL:    "https://huggingface.co/diyengineering/HAL-9000-Piper-TTS/resolve/main/hal.onnx.json",
		modelSHA256:  "0e08c82dc027bc72b8b839324801709e205e8c201ccae171b92e37a664d94361",
		configSHA256: "cb6f82c03fc9e6db1f3b6978b9601bab9854f92c40d3a0681501944b8c26745e",
	},
	{
		display:      "Danny",
		modelFile:    "en_US-danny-low.onnx",
		configFile:   "en_US-danny-low.onnx.json",
		modelURL:     "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/danny/low/en_US-danny-low.onnx",
		configURL:    "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/danny/low/en_US-danny-low.onnx.json",
		modelSHA256:  "56a9ae9499e961514f060aac2866cb323a21e5989592fc4f208e56fdc323ab64",
		configSHA256: "191dea1ba9863199d8ca2e9048f83b219219fb450f62767ee02f1bc4568ce4f4",
	},
	{
		display:      "Kathleen",
		modelFile:    "en_US-kathleen-low.onnx",
		configFile:   "en_US-kathleen-low.onnx.json",
		modelURL:     "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/kathleen/low/en_US-kathleen-low.onnx",
		configURL:    "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/kathleen/low/en_US-kathleen-low.onnx.json",
		modelSHA256:  "87adf17f5326bc0782282147a8b9788406236245f0f9b0e68dacb651bc1de8b6",
		configSHA256: "39ebab88416edce0f63781754651788620cb97b9bb73ddf3c01f28e29a648feb",
	},
}

type voiceStatus int

const (
	voiceLoading voiceStatus = iota
	voiceReady
	voiceFallback
)

type halVoice struct {
	mu sync.Mutex
	// playMu serializes audio playback so utterances never overlap. It is
	// separate from v.mu so state reads/writes are never blocked on playback.
	playMu sync.Mutex
	// downloadMu serializes model downloads (loadModel vs switchVoice) so two
	// goroutines never write the same model file concurrently.
	downloadMu   sync.Mutex
	ackIndex     int
	voiceDir     string
	piperPath    string
	libDir       string
	modelPath    string
	ready        bool
	status       voiceStatus
	currentVoice int
	initDone     chan voiceStatus // receives the final status of background init
}

func newHALVoice() *halVoice {
	home, _ := os.UserHomeDir()
	voiceDir := filepath.Join(home, ".config", "hal9000", "voice")
	v := &halVoice{voiceDir: voiceDir, status: voiceLoading, initDone: make(chan voiceStatus, 1)}
	// Heavy init (network download + tar extraction) runs in the background so
	// the TUI appears immediately. sayAsync falls back to macOS `say` while
	// !ready, so voice is usable the moment the UI loads and upgrades to piper
	// once setup completes. All shared fields are assigned under v.mu inside
	// setupPiper/loadModel since they now run concurrently with sayAsync.
	go func() {
		v.setupPiper()
		v.loadModel(0)
		v.mu.Lock()
		s := v.status
		v.mu.Unlock()
		v.initDone <- s
	}()
	return v
}

// getCurrentVoice returns the current voice index under the lock.
func (v *halVoice) getCurrentVoice() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.currentVoice
}

// requiredPiperLibs are the @rpath dylib names the pinned piper release
// (2023.11.14) links against. They ship in the phonemize tarball as version
// symlinks, so a present-and-valid symlink must resolve here for piper to run.
var requiredPiperLibs = []string{
	"libespeak-ng.1.dylib",
	"libpiper_phonemize.1.dylib",
}

// piperLibsResolvable reports whether every runtime lib piper needs is present
// and resolvable in libDir. os.Stat follows symlinks, so a valid symlink passes
// and a missing or dangling one fails — which is exactly the broken-install
// state we want to detect and repair.
func piperLibsResolvable(libDir string) bool {
	for _, name := range requiredPiperLibs {
		if _, err := os.Stat(filepath.Join(libDir, name)); err != nil {
			return false
		}
	}
	return true
}

// setupPiper ensures the piper binary and its runtime dylibs (including the
// required @rpath symlinks) are installed, repairing a broken install on boot.
// It performs network I/O WITHOUT holding v.mu and assigns shared fields under
// the lock at the end (or v.status on failure) because it runs concurrently
// with sayAsync.
func (v *halVoice) setupPiper() {
	piperBin := filepath.Join(v.voiceDir, "piper", "piper")
	libDir := filepath.Join(v.voiceDir, "piper-phonemize", "lib")

	if fileExists(piperBin) && piperLibsResolvable(libDir) {
		v.mu.Lock()
		v.piperPath = piperBin
		v.libDir = libDir
		v.mu.Unlock()
		return
	}

	os.MkdirAll(v.voiceDir, 0755)

	arch := "aarch64"
	if runtime.GOARCH == "amd64" {
		arch = "x64"
	}

	if !fileExists(piperBin) {
		tarURL := piperReleaseBase + fmt.Sprintf("piper_macos_%s.tar.gz", arch)
		if err := downloadAndExtractTar(tarURL, v.voiceDir, piperTarSHA256[arch]); err != nil {
			v.mu.Lock()
			v.status = voiceFallback
			v.mu.Unlock()
			return
		}
		os.Chmod(piperBin, 0755)
	}

	// Re-download/re-extract whenever the required runtime libs do not resolve.
	// This recreates the version symlinks (via the symlink handling in
	// downloadAndExtractTar) and heals installs that only have the versioned
	// dylibs but are missing the @rpath symlinks piper loads.
	if !piperLibsResolvable(libDir) {
		tarURL := phonemizeBase + fmt.Sprintf("piper-phonemize_macos_%s.tar.gz", arch)
		if err := downloadAndExtractTar(tarURL, v.voiceDir, phonemizeTarSHA256[arch]); err != nil {
			v.mu.Lock()
			v.status = voiceFallback
			v.mu.Unlock()
			return
		}
	}

	v.mu.Lock()
	v.piperPath = piperBin
	v.libDir = libDir
	v.mu.Unlock()
}

// ensureModelFiles downloads (if necessary) and integrity-verifies the model
// and config files for the given voice index, returning the on-disk model path.
// It performs network I/O and MUST NOT be called while holding v.mu. It does not
// mutate any shared voice state; only v.piperPath / v.voiceDir (set once during
// construction) are read, under a brief lock.
func (v *halVoice) ensureModelFiles(idx int) (string, error) {
	v.mu.Lock()
	piperPath := v.piperPath
	voiceDir := v.voiceDir
	v.mu.Unlock()

	if piperPath == "" {
		return "", fmt.Errorf("piper not available")
	}

	entry := voiceModels[idx]
	modelFile := filepath.Join(voiceDir, entry.modelFile)
	configFile := filepath.Join(voiceDir, entry.configFile)

	// Serialize downloads so loadModel and switchVoice never race on the same
	// files. v.mu is never held at the same time as downloadMu.
	v.downloadMu.Lock()
	defer v.downloadMu.Unlock()

	if !fileExists(modelFile) {
		if err := downloadFileVerified(entry.modelURL, modelFile, entry.modelSHA256); err != nil {
			return "", err
		}
	}
	if !fileExists(configFile) {
		if err := downloadFileVerified(entry.configURL, configFile, entry.configSHA256); err != nil {
			return "", err
		}
	}

	return modelFile, nil
}

// loadModel prepares the initial voice during background boot init. It performs
// network I/O via ensureModelFiles WITHOUT holding v.mu, then assigns the shared
// state fields under the lock because it runs concurrently with sayAsync.
func (v *halVoice) loadModel(idx int) {
	modelPath, err := v.ensureModelFiles(idx)
	if err != nil {
		v.mu.Lock()
		v.status = voiceFallback
		v.mu.Unlock()
		return
	}
	v.mu.Lock()
	v.modelPath = modelPath
	v.currentVoice = idx
	v.ready = true
	v.status = voiceReady
	v.mu.Unlock()
}

// switchVoice performs any required (verified) downloads OUTSIDE the lock so the
// Bubble Tea Update goroutine / sayAsync are never blocked on network I/O. Only
// the in-memory model-pointer swap happens under v.mu. Selecting an
// already-downloaded voice is fast: ensureModelFiles short-circuits on
// fileExists and only the lock-guarded swap runs.
func (v *halVoice) switchVoice(idx int) string {
	if idx < 0 || idx >= len(voiceModels) {
		return "Invalid voice selection."
	}

	entry := voiceModels[idx]

	modelPath, err := v.ensureModelFiles(idx)
	if err != nil {
		v.mu.Lock()
		v.status = voiceFallback
		v.mu.Unlock()
		return fmt.Sprintf("Failed to load %s — falling back to macOS say.", entry.display)
	}

	v.mu.Lock()
	v.modelPath = modelPath
	v.currentVoice = idx
	v.ready = true
	v.status = voiceReady
	v.mu.Unlock()

	return fmt.Sprintf("Voice: %s", entry.display)
}

func (v *halVoice) sayAsync(text string) {
	go func() {
		v.mu.Lock()
		ready := v.ready
		piperPath := v.piperPath
		modelPath := v.modelPath
		libDir := v.libDir
		v.mu.Unlock()

		// Hold playMu (not v.mu) during synthesis/playback so state accessors
		// like acknowledge() never block on audio.
		v.playMu.Lock()
		defer v.playMu.Unlock()

		if ready {
			tmp, err := os.CreateTemp("", "hal9000_voice-*.wav")
			if err == nil {
				wavFile := tmp.Name()
				tmp.Close()
				defer os.Remove(wavFile)
				cmd := exec.Command(piperPath, "--model", modelPath, "--output_file", wavFile)
				cmd.Stdin = strings.NewReader(text)
				cmd.Env = append(os.Environ(), "DYLD_LIBRARY_PATH="+libDir)
				if cmd.Run() == nil {
					exec.Command("afplay", wavFile).Run()
					return
				}
			}
		}

		if runtime.GOOS == "darwin" {
			cmd := exec.Command("say", "-r", "220", "-v", "Daniel", text)
			if cmd.Run() != nil {
				exec.Command("say", "-r", "220", text).Run()
			}
		}
	}()
}

// sayShort speaks brief status lines; anything too long to be a status blip
// is replaced with a rotating acknowledgement. Measured in runes so multibyte
// text isn't unfairly truncated.
func (v *halVoice) sayShort(text string) {
	if len([]rune(text)) < 200 {
		v.sayAsync(text)
	} else {
		v.acknowledge()
	}
}

func (v *halVoice) acknowledge() {
	v.mu.Lock()
	phrase := acks[v.ackIndex%len(acks)]
	v.ackIndex++
	v.mu.Unlock()
	v.sayAsync(phrase)
}

// ── Download helpers ────────────────────────────────────────

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

const maxDownloadBytes = 500 * 1024 * 1024 // 500 MB

// verifyFileSHA256 computes the SHA-256 of the file at path and compares it to
// expected (lowercase hex). An empty expected string is a sentinel meaning the
// digest has not been pinned yet — verification is skipped in that case.
func verifyFileSHA256(path, expected string) error {
	if expected == "" {
		// Not pinned — skip enforcement. Maintainer must fill in the digest.
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, expected) {
		return fmt.Errorf("integrity check failed for %s: got %s, want %s", filepath.Base(path), got, expected)
	}
	return nil
}

// downloadFileVerified downloads url to dest and verifies it against the pinned
// expectedSHA before returning. On a digest mismatch the partial/forged file is
// deleted and an error is returned so callers fall back to macOS `say`.
func downloadFileVerified(url, dest, expectedSHA string) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download failed: %d", resp.StatusCode)
	}
	// Download to a temp file in the same directory so dest only ever exists
	// as a complete, verified file (rename is atomic on one filesystem).
	tmp, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, io.LimitReader(resp.Body, maxDownloadBytes)); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := verifyFileSHA256(tmpPath, expectedSHA); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, dest)
}

// downloadAndExtractTar downloads the tarball at url to a temp file, verifies it
// against the pinned expectedSHA, and only then extracts it into destDir. This
// guarantees the piper executable / dylibs are integrity-checked before they are
// ever chmod'd and executed. On mismatch the download is deleted and an error
// returned so callers fall back to macOS `say`.
func downloadAndExtractTar(url, destDir, expectedSHA string) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download failed: %d", resp.StatusCode)
	}

	tmp, err := os.CreateTemp("", "hal9000_tar-*.tar.gz")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, io.LimitReader(resp.Body, maxDownloadBytes)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := verifyFileSHA256(tmpPath, expectedSHA); err != nil {
		return err
	}

	tf, err := os.Open(tmpPath)
	if err != nil {
		return err
	}
	defer tf.Close()

	gz, err := gzip.NewReader(tf)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		if hdr.Name == "" || strings.Contains(hdr.Name, "..") || filepath.IsAbs(hdr.Name) {
			continue
		}
		target := filepath.Join(destDir, hdr.Name)
		cleanDest := filepath.Clean(destDir)
		if target != cleanDest && !strings.HasPrefix(target, cleanDest+string(os.PathSeparator)) {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			os.MkdirAll(target, 0755)
		case tar.TypeReg:
			os.MkdirAll(filepath.Dir(target), 0755)
			f, err := os.Create(target)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			if hdr.Mode&0111 != 0 {
				os.Chmod(target, 0755)
			}
		case tar.TypeSymlink:
			// Symlink targets are normally relative siblings (just a
			// filename), which is expected and fine. Reject only links whose
			// target is absolute or escapes destDir.
			if filepath.IsAbs(hdr.Linkname) {
				continue
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), hdr.Linkname))
			if resolved != cleanDest && !strings.HasPrefix(resolved, cleanDest+string(os.PathSeparator)) {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				continue
			}
			os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				continue
			}
		case tar.TypeLink:
			// Hard link target is interpreted relative to destDir and must
			// stay within it.
			linkTarget := filepath.Join(destDir, hdr.Linkname)
			cleanLink := filepath.Clean(linkTarget)
			if cleanLink != cleanDest && !strings.HasPrefix(cleanLink, cleanDest+string(os.PathSeparator)) {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				continue
			}
			os.Remove(target)
			if err := os.Link(cleanLink, target); err != nil {
				continue
			}
		}
	}
	return nil
}
