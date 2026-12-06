package main

import (
	"context"
	"flag"
	"fmt"
)

// retainedImageLister reads the image references that host image collection
// must keep. worker_image_retention is the only DB-backed protection source;
// host-local sources (running workers, rollout receipts) stay in the shell
// collector that can see them.
type retainedImageLister interface {
	ListRetainedImages(context.Context) ([]string, error)
}

type retainedImagesOutput struct {
	ProtectedImages []string `json:"protected_images"`
}

// retainedImages backs `worker-deployctl retained-images`. The worker host
// collector treats any error or malformed output as "retention unknown" and
// removes no images, so this must never report a partial list as complete.
func retainedImages(ctx context.Context, store retainedImageLister, args []string) (retainedImagesOutput, bool, error) {
	fs := flag.NewFlagSet("retained-images", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return retainedImagesOutput{}, false, err
	}
	if fs.NArg() != 0 {
		return retainedImagesOutput{}, false, fmt.Errorf("retained-images takes no positional arguments")
	}
	images, err := store.ListRetainedImages(ctx)
	if err != nil {
		return retainedImagesOutput{}, *jsonOut, err
	}
	if images == nil {
		images = []string{}
	}
	return retainedImagesOutput{ProtectedImages: images}, *jsonOut, nil
}
