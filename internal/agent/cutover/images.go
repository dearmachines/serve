package cutover

import (
	"context"

	"github.com/uptimenine/serve/internal/agent/healing"
	"github.com/uptimenine/serve/internal/planner"
	"github.com/uptimenine/serve/internal/runtime"
)

// RemoveImages deletes the images of removed containers so retired releases
// do not fill the host's disk. It is best effort: the containers are already
// gone, so a failure is reported as an image_removal_failed event built from
// event, never returned.
//
// The runtime keeps any image a container still uses. Images named by a
// rollback baseline are kept as well, so a rollback can recreate containers
// that retention or prune already removed even when the registry is
// unreachable. They become removable once a deploy replaces the baseline.
func RemoveImages(ctx context.Context, rt runtime.Runtime, sink healing.EventSink, event healing.LifecycleEvent, images []runtime.Image, baselines func() ([]planner.DesiredState, error)) {
	if len(images) == 0 {
		return
	}
	states, baselineErr := baselines()
	keep := map[string]bool{}
	for _, state := range states {
		for _, container := range state.Containers {
			keep[container.Image] = true
		}
	}

	// A baseline names its images by reference only. When a removed container
	// supplies the ID for the same reference, rely on that candidate: it lets
	// the runtime notice a tag that has since moved to a newer image.
	identified := map[string]bool{}
	for _, image := range images {
		if image.ID != "" {
			identified[image.Ref] = true
		}
	}

	event.Name = "image_removal_failed"
	seen := map[runtime.Image]bool{}
	for _, image := range images {
		if image.Ref == "" || seen[image] || keep[image.Ref] || (image.ID == "" && identified[image.Ref]) {
			continue
		}
		seen[image] = true
		// Without the baselines nothing proves the image is unneeded.
		err := baselineErr
		if err == nil {
			err = rt.RemoveImage(ctx, image)
		}
		if err != nil && sink != nil {
			event.Image = image.Ref
			_ = sink.Emit(ctx, event)
		}
	}
}

// baselineImages lists the images a rollback baseline's containers run. Their
// image IDs are unknown: the containers may no longer exist.
func baselineImages(baseline planner.DesiredState) []runtime.Image {
	images := make([]runtime.Image, 0, len(baseline.Containers))
	for _, container := range baseline.Containers {
		images = append(images, runtime.Image{Ref: container.Image})
	}
	return images
}
