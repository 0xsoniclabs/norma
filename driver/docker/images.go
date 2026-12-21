// Copyright 2024 Fantom Foundation
// This file is part of Norma System Testing Infrastructure for Sonic.
//
// Norma is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Norma is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Norma. If not, see <http://www.gnu.org/licenses/>.

package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/pkg/jsonmessage"
)

// sonicRepositoryURL is the canonical remote source used when building
// non-local Sonic images on demand.
const sonicRepositoryURL = "https://github.com/0xsoniclabs/sonic.git"

// DefaultSonicLocalPath is the default path used as the build context when
// building the "sonic:local" image. It is interpreted relative to the Norma
// build root (see ResolveBuildRoot) unless overridden with SetSonicLocalPath
// to point at an arbitrary location on disk.
const DefaultSonicLocalPath = "sonic"

// sonicLocalPath is the currently configured path used as the docker build
// context for the "sonic:local" image. It defaults to DefaultSonicLocalPath
// and can be overridden with SetSonicLocalPath (for example from a CLI flag).
var sonicLocalPath = DefaultSonicLocalPath

// SetSonicLocalPath configures the path used as the docker build context for
// the "sonic:local" image. An empty path resets the configuration to the
// built-in default (DefaultSonicLocalPath).
//
// The path may be absolute or relative; when relative it is resolved against
// the Norma build root at build time.
func SetSonicLocalPath(path string) {
	if path == "" {
		sonicLocalPath = DefaultSonicLocalPath
		return
	}
	sonicLocalPath = path
}

// SonicLocalPath returns the currently configured path used as the docker
// build context for the "sonic:local" image.
func SonicLocalPath() string {
	return sonicLocalPath
}

// imageBuildKind describes how an image should be materialized when it is not
// already available locally.
type imageBuildKind int

const (
	// imageBuildNone means no local build strategy applies. In this case the
	// image is obtained by pullImage.
	imageBuildNone imageBuildKind = iota
	// imageBuildSonicRemote means the image should be built from the remote
	// Sonic repository URL (optionally pinned to a tag via #<tag>).
	imageBuildSonicRemote
	// imageBuildSonicLocal means the image should be built from local Sonic
	// sources (the repository's "sonic" directory).
	imageBuildSonicLocal
)

// imageBuildPlan captures the selected provisioning strategy for one image
// reference.
//
// clientSrc is passed to docker build as the value of the "client-src" build
// context expected by the repository Dockerfile.
type imageBuildPlan struct {
	kind      imageBuildKind
	clientSrc string
}

// EnsureImages makes sure the given image refs are locally available.
//
// The function provides the runtime image provisioning path used by
// scenario execution. It performs the following steps:
//
//  1. Normalize and deduplicate image references, leaving out those already
//     ensured.
//  2. Resolve the Norma build root (see ResolveBuildRoot).
//  3. For each image:
//     - choose build or pull strategy via planImage;
//     - build (Sonic-specific refs) or pull (all other refs).
//
// For Sonic image refs, it lazily builds from the project's Dockerfile:
//   - sonic: from sonicRepositoryURL
//   - sonic:local: from the currently configured sonic local path (see
//     SetSonicLocalPath / SonicLocalPath, default DefaultSonicLocalPath)
//   - sonic:<tag>: from sonicRepositoryURL#<tag>
//   - sonic:<commit hash>: from sonicRepositoryURL#<commit hash>
//
// Other images are pulled.
//
// Each image is ensured once per process, so a run builds or pulls it once
// however many nodes use it, and its nodes run the same binary. Concurrent
// callers wait for the one ensuring an image. Repeated builds across runs rely
// on Docker's own image/layer cache.
func EnsureImages(ctx context.Context, imageRefs []string, buildRoot string) error {
	for _, ref := range NormalizeImageRefs(imageRefs) {
		if _, err := ensured.do(ctx, imageKey(ref), func() (struct{}, error) {
			return struct{}{}, ensureImage(ctx, ref, buildRoot)
		}); err != nil {
			return err
		}
	}
	return nil
}

// EnsureImage makes the image available to the client's daemon. Images are
// built or pulled by the local daemon, which a remote daemon gets a copy from
// once per image.
func (c *Client) EnsureImage(ctx context.Context, ref string) error {
	if err := EnsureImages(ctx, []string{ref}, ""); err != nil {
		return err
	}
	if c.host == "" {
		return nil
	}
	_, err := c.copied.do(ctx, imageKey(ref), func() (struct{}, error) {
		return struct{}{}, c.copyImageFromLocal(ctx, ref)
	})
	return err
}

func (c *Client) copyImageFromLocal(ctx context.Context, ref string) error {
	local, err := NewClient()
	if err != nil {
		return err
	}
	defer func() { _ = local.Close() }()
	want, _, err := local.cli.ImageInspectWithRaw(ctx, ref)
	if err != nil {
		return fmt.Errorf("failed to inspect local image %s: %w", ref, err)
	}
	// A tag left on the host by an earlier run may name an older build.
	if have, _, err := c.cli.ImageInspectWithRaw(ctx, ref); err == nil && sameBuild(have, want) {
		return nil
	}
	slog.Info("copying image to remote docker", "image", ref, "host", c.host)
	archive, err := local.cli.ImageSave(ctx, []string{ref})
	if err != nil {
		return fmt.Errorf("failed to export image %s: %w", ref, err)
	}
	defer func() { _ = archive.Close() }()
	resp, err := c.cli.ImageLoad(ctx, archive, true)
	if err != nil {
		return fmt.Errorf("failed to load image %s into %s: %w", ref, c.host, err)
	}
	// The load completes as its response is read; Docker reports a failed
	// load in the response, after answering the request with success.
	err = jsonmessage.DisplayJSONMessagesStream(resp.Body, io.Discard, 0, false, nil)
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("failed to load image %s into %s: %w", ref, c.host, err)
	}
	// An older build keeps the tag if the load failed unreported.
	have, _, err := c.cli.ImageInspectWithRaw(ctx, ref)
	if err != nil {
		return fmt.Errorf("image %s is missing in %s after loading it: %w", ref, c.host, err)
	}
	if !sameBuild(have, want) {
		return fmt.Errorf("image %s in %s is not the local build after loading it", ref, c.host)
	}
	return nil
}

// sameBuild reports whether two daemons hold the same build of an image. The
// image ID cannot tell: a daemon with the containerd image store gives an
// image another ID than one with the classic store. The creation time, the
// layers and the configuration, which make up the build, are the same in both.
func sameBuild(a, b types.ImageInspect) bool {
	return a.Created == b.Created &&
		slices.Equal(a.RootFS.Layers, b.RootFS.Layers) &&
		reflect.DeepEqual(a.Config, b.Config)
}

// ensured holds the images ensured by this process, by imageKey.
var ensured onceByKey[struct{}]

// imageKey identifies the Docker image a reference names, so that references
// naming one image, such as "sonic" and "sonic:latest", share its build and
// its version. A reference Docker cannot parse is its own key.
func imageKey(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ref
	}
	return reference.TagNameOnly(named).String()
}

// ensureImage builds or pulls the given reference.
func ensureImage(ctx context.Context, ref string, buildRoot string) error {
	if buildRoot == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("failed to get working directory: %w", err)
		}
		buildRoot = cwd
	}
	buildRoot, err := ResolveBuildRoot(buildRoot)
	if err != nil {
		return err
	}
	slog.Info("resolved build root", "path", buildRoot)

	cli, err := NewClient()
	if err != nil {
		return fmt.Errorf("failed to create docker client: %w", err)
	}
	defer func() {
		_ = cli.Close()
	}()

	plan := planImage(ref)
	start := time.Now()
	switch plan.kind {
	case imageBuildSonicRemote, imageBuildSonicLocal:
		slog.Info("building image", "ref", ref, "clientSrc", plan.clientSrc)
		if err := buildImage(ctx, buildRoot, ref, plan.clientSrc); err != nil {
			return err
		}
	case imageBuildNone:
		slog.Info("pulling image", "ref", ref)
		if err := pullImage(ctx, cli, ref); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported image plan for %q", ref)
	}
	slog.Info("image ready", "ref", ref, "took", time.Since(start))
	return nil
}

// NormalizeImageRefs removes empty refs, deduplicates, and returns image refs
// in lexical order.
func NormalizeImageRefs(in []string) []string {
	set := map[string]bool{}
	for _, imageRef := range in {
		if strings.TrimSpace(imageRef) == "" {
			continue
		}
		set[imageRef] = true
	}
	out := make([]string, 0, len(set))
	for imageRef := range set {
		out = append(out, imageRef)
	}
	sort.Strings(out)
	return out
}

// pullImage pulls imageRef from the configured registry and consumes the entire
// pull stream.
//
// Fully draining the stream ensures the pull operation completes and daemon
// resources are released before returning.
func pullImage(ctx context.Context, cli *Client, imageRef string) error {
	reader, err := cli.cli.ImagePull(ctx, imageRef, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("failed to pull image %q: %w", imageRef, err)
	}
	defer func() {
		_ = reader.Close()
	}()

	if _, err := io.Copy(io.Discard, reader); err != nil {
		return fmt.Errorf("failed to read pull output for image %q: %w", imageRef, err)
	}
	return nil
}

// buildImage builds imageRef using the repository Dockerfile located under
// buildRoot.
//
// The build passes "client-src=<clientSrc>" as an additional build context,
// matching the Dockerfile convention used by Norma. BuildKit is enabled
// explicitly via environment variable to keep behavior aligned with existing
// developer workflows.
//
// On failure, the function returns the docker command error along with captured
// combined stdout/stderr output to aid diagnostics.
func buildImage(ctx context.Context, buildRoot, imageRef, clientSrc string) error {
	args := []string{"build", "--build-context", fmt.Sprintf("client-src=%s", clientSrc), ".", "-t", imageRef}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = buildRoot
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to build image %q: %w\n%s", imageRef, err, strings.TrimSpace(string(output)))
	}
	return nil
}

// planImage resolves imageRef into an internal build plan.
//
// Current mapping rules:
//   - "sonic"       => remote build from sonicRepositoryURL
//   - "sonic:local" => local build from the currently configured sonic local
//     path (see SetSonicLocalPath / SonicLocalPath, default
//     DefaultSonicLocalPath)
//   - "sonic:<tag>" => remote build from sonicRepositoryURL#<tag>
//   - "sonic:<commit hash>" => remote build from sonicRepositoryURL#<commit hash>
//   - everything else => no build strategy (pull)
//
// The returned plan is consumed by EnsureImages.
func planImage(imageRef string) imageBuildPlan {
	if imageRef == "sonic" {
		return imageBuildPlan{kind: imageBuildSonicRemote, clientSrc: sonicRepositoryURL}
	}
	if imageRef == "sonic:local" {
		return imageBuildPlan{kind: imageBuildSonicLocal, clientSrc: sonicLocalPath}
	}
	if imageRef == "sonic:latest" {
		// "latest" is a Docker tag convention, not a git ref; build from repo HEAD.
		return imageBuildPlan{kind: imageBuildSonicRemote, clientSrc: sonicRepositoryURL}
	}
	if tag, ok := strings.CutPrefix(imageRef, "sonic:"); ok {
		if tag != "" {
			return imageBuildPlan{
				kind:      imageBuildSonicRemote,
				clientSrc: fmt.Sprintf("%s#%s", sonicRepositoryURL, tag),
			}
		}
	}
	return imageBuildPlan{kind: imageBuildNone}
}

// WillBuildImage reports whether EnsureImages will build (not pull) the given
// image reference.
//
// This is true for Sonic image refs handled via local or remote source build
// contexts (e.g. sonic, sonic:local, sonic:<tag-or-commit>). For all other
// refs, EnsureImages will pull instead.
func WillBuildImage(imageRef string) bool {
	plan := planImage(imageRef)
	return plan.kind == imageBuildSonicRemote || plan.kind == imageBuildSonicLocal
}

// deduplicateAndSort removes blank entries, deduplicates refs, and returns
// them in lexical order.
//
// Sorting keeps execution deterministic and log output stable across runs.
func deduplicateAndSort(in []string) []string {
	return NormalizeImageRefs(in)
}

// resolveBuildRoot finds the Norma repository root to execute docker builds.
// See ResolveBuildRoot.
func resolveBuildRoot(startDir string) (string, error) {
	return ResolveBuildRoot(startDir)
}

// normaModulePath is the Go module path of this repository. It is the only
// marker that uniquely identifies the Norma root: generic markers such as
// Dockerfile or Makefile are also present in the vendored `sonic/`
// sub-tree, so matching on those would happily build the wrong project.
const normaModulePath = "module github.com/0xsoniclabs/norma"

// ResolveBuildRoot finds the Norma repository root to execute docker builds.
//
// Starting from startDir, it walks up parent directories until it finds a
// directory containing both:
//   - Dockerfile
//   - go.mod declaring the Norma module
//
// This guards against running docker build in unrelated directories while
// keeping call sites simple.
func ResolveBuildRoot(startDir string) (string, error) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve build root: %w", err)
	}

	for {
		if fileExists(filepath.Join(dir, "Dockerfile")) &&
			isNormaModuleDir(dir) {
			return dir, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	return "", errors.New(
		"unable to locate norma build root with Dockerfile and go.mod for " +
			"module github.com/0xsoniclabs/norma")
}

// isNormaModuleDir reports whether dir holds the go.mod of the Norma module.
func isNormaModuleDir(dir string) bool {
	content, err := os.ReadFile(filepath.Join(dir, "go.mod")) //#nosec G304 -- path is derived from the search root
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(content)) {
		if strings.TrimSpace(line) == normaModulePath {
			return true
		}
	}
	return false
}

// fileExists reports whether path exists and is a regular file-like entry
// (i.e. not a directory).
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
