package downloader

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
	"pmv-dl/internal/postprocessor"
)

func DownloadPlaylist(ctx context.Context, client *http.Client, pr *extractor.PlaylistResult, opts common.DownloadOptions) error {
	if pr == nil {
		return fmt.Errorf("playlist result is nil")
	}

	toStdout := opts.ToStdout || opts.OutputDir == "-"
	opts.ToStdout = toStdout

	var playlistDir string
	if !toStdout {
		playlistDir = filepath.Join(opts.OutputDir, common.SanitizeFilename(pr.Title))
		if err := os.MkdirAll(playlistDir, 0755); err != nil {
			return fmt.Errorf("failed to create playlist directory %s: %w", playlistDir, err)
		}
	}

	totalEntries := len(pr.Entries)
	if totalEntries == 0 {
		return fmt.Errorf("playlist %q is empty", pr.Title)
	}

	selectedIndices := common.ParsePlaylistIndices(opts.PlaylistItems, totalEntries, opts.PlaylistStart, opts.PlaylistEnd)

	var filteredEntries []extractor.PlaylistEntry
	for i := 1; i <= totalEntries; i++ {
		if !selectedIndices[i] {
			continue
		}
		entry := pr.Entries[i-1]

		if opts.NoImages && entry.Type == extractor.ResultTypeImage {
			continue
		}
		if opts.ImagesOnly && entry.Type != extractor.ResultTypeImage {
			continue
		}

		filteredEntries = append(filteredEntries, entry)
	}

	if len(filteredEntries) == 0 {
		fmt.Fprintf(os.Stderr, "No items selected in playlist/gallery %q with the current filters.\n", pr.Title)
		return nil
	}

	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "\nDownloading playlist/gallery: %s (%d of %d items selected)\n", pr.Title, len(filteredEntries), totalEntries)
		if !toStdout {
			fmt.Fprintf(os.Stderr, "Saving into: %s\n\n", playlistDir)
		}
	}

	succeeded := 0
	failed := 0

	for idx, entry := range filteredEntries {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if !opts.Quiet {
			fmt.Fprintf(os.Stderr, "[%d/%d] Processing %s: %s\n", idx+1, len(filteredEntries), entry.Type, entry.Title)
		}

		entryKey := ArchiveKeyForURL(entry.URL)
		if entryKey == "" {
			entryKey = ArchiveKeyForURL(entry.StreamURL)
		}
		if !toStdout && entryKey != "" {
			if found, err := ArchiveContains(opts.DownloadArchive, entryKey); err != nil {
				log.Printf("Warning: failed to read download archive %s: %v", opts.DownloadArchive, err)
			} else if found {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "Already in archive: %s\n", entryKey)
				}
				succeeded++
				continue
			}
		}

		switch entry.Type {
		case extractor.ResultTypeVideo:
			var vr *extractor.VideoResult
			if entry.StreamURL != "" {
				vr = &extractor.VideoResult{
					Title:        entry.Title,
					PageURL:      entry.URL,
					StreamURL:    entry.StreamURL,
					Referer:      entry.URL,
					ThumbnailURL: entry.ThumbnailURL,
				}
			} else {
				entryURL, err := common.ValidateRemoteURL(entry.URL)
				if err != nil {
					log.Printf("Warning: skipping invalid item URL %s: %v", entry.URL, err)
					failed++
					continue
				}
				extr := extractor.Find(entryURL)
				if extr == nil {
					log.Printf("Warning: no extractor found for %s", entry.URL)
					failed++
					continue
				}
				singleOpts := opts
				singleOpts.NoPlaylist = true
				res, err := extr.Extract(ctx, client, entryURL, singleOpts)
				if err != nil {
					log.Printf("Warning: failed to extract item %s: %v", entry.URL, err)
					failed++
					continue
				}
				if res.Type != extractor.ResultTypeVideo || res.Video == nil {
					log.Printf("Warning: expected video result for %s", entry.URL)
					failed++
					continue
				}
				vr = res.Video
				if vr.ThumbnailURL == "" {
					vr.ThumbnailURL = entry.ThumbnailURL
				}
			}

			itemOpts := opts
			if !toStdout {
				itemOpts.OutputDir = playlistDir
			}
			filePath, skipped, err := downloadVideo(ctx, client, vr, itemOpts)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				log.Printf("Warning: failed to download video %s: %v", entry.Title, err)
				failed++
			} else {
				succeeded++
				ppFailed := false
				if !skipped && filePath != "" && filePath != "-" && !itemOpts.ToStdout {
					ppOpts := effectivePostProcOpts(filePath, itemOpts)
					if ppErr := postprocessor.RunPipeline(ctx, &postprocessor.MediaInfo{
						FilePath:     filePath,
						Title:        vr.Title,
						ThumbnailURL: vr.ThumbnailURL,
						Referer:      vr.Referer,
						HTTPClient:   client,
					}, ppOpts); ppErr != nil {
						log.Printf("Warning: postprocessing failed for %s: %v", entry.Title, ppErr)
						ppFailed = true
					}
				}
				if !ppFailed && !toStdout {
					recKey := ArchiveKeyForVideo(vr)
					if recKey == "" {
						recKey = entryKey
					}
					if err := ArchiveRecord(opts.DownloadArchive, recKey); err != nil {
						log.Printf("Warning: failed to update download archive %s: %v", opts.DownloadArchive, err)
					}
				}
			}

		case extractor.ResultTypeImage:
			if toStdout {
				log.Printf("Warning: skipping image %s while streaming to stdout", entry.Title)
				continue
			}

			var ir *extractor.ImageResult
			if len(entry.ImageURLs) > 0 {
				ir = &extractor.ImageResult{
					Title:     entry.Title,
					PageURL:   entry.URL,
					ImageURLs: entry.ImageURLs,
					Referer:   entry.URL,
				}
			} else {
				entryURL, err := common.ValidateRemoteURL(entry.URL)
				if err != nil {
					log.Printf("Warning: skipping invalid image URL %s: %v", entry.URL, err)
					failed++
					continue
				}
				extr := extractor.Find(entryURL)
				if extr == nil {
					log.Printf("Warning: no extractor found for %s", entry.URL)
					failed++
					continue
				}
				singleOpts := opts
				singleOpts.NoPlaylist = true
				res, err := extr.Extract(ctx, client, entryURL, singleOpts)
				if err != nil {
					log.Printf("Warning: failed to extract image item %s: %v", entry.URL, err)
					failed++
					continue
				}
				if res.Type != extractor.ResultTypeImage || res.Image == nil {
					log.Printf("Warning: expected image result for %s", entry.URL)
					failed++
					continue
				}
				ir = res.Image
			}

			imgOpts := opts
			imgOpts.OutputDir = playlistDir
			if err := DownloadImage(ctx, client, ir, imgOpts); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				log.Printf("Warning: failed to download image %s: %v", entry.Title, err)
				failed++
			} else {
				succeeded++
				if !toStdout {
					recKey := ArchiveKeyForImage(ir)
					if recKey == "" {
						recKey = entryKey
					}
					if err := ArchiveRecord(opts.DownloadArchive, recKey); err != nil {
						log.Printf("Warning: failed to update download archive %s: %v", opts.DownloadArchive, err)
					}
				}
			}

		default:
			log.Printf("Warning: unsupported playlist entry type %s for %s", entry.Type, entry.Title)
			failed++
		}

		fmt.Fprintln(os.Stderr)
	}

	if succeeded == 0 && failed > 0 {
		return fmt.Errorf("all %d selected playlist/gallery items failed to download", failed)
	}
	if succeeded > 0 && failed > 0 {
		return fmt.Errorf("%w: %d succeeded, %d failed in %q", common.ErrPartialSuccess, succeeded, failed, pr.Title)
	}

	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Finished downloading playlist/gallery: %s (%d succeeded, %d failed)\n", pr.Title, succeeded, failed)
	}
	return nil
}
