package downloader

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
	"pmv-dl/internal/postprocessor"
)

func effectivePostProcOpts(filePath string, opts common.DownloadOptions) common.DownloadOptions {
	if strings.EqualFold(filepath.Ext(filePath), ".ts") &&
		opts.RemuxVideo == "" &&
		opts.RecodeVideo == "" &&
		!opts.ExtractAudio {
		if _, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation); err == nil {
			opts.RemuxVideo = "mp4"
		}
	}
	return opts
}

func Download(ctx context.Context, client *http.Client, res *extractor.Result, opts common.DownloadOptions) error {
	if res == nil {
		return fmt.Errorf("extraction result is nil")
	}

	switch res.Type {
	case extractor.ResultTypeVideo:
		if res.Video == nil {
			return fmt.Errorf("video result is missing")
		}
		archiveKey := ArchiveKeyForVideo(res.Video)
		if !opts.ToStdout {
			if found, err := ArchiveContains(opts.DownloadArchive, archiveKey); err != nil {
				return fmt.Errorf("failed to read download archive %s: %w", opts.DownloadArchive, err)
			} else if found {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "Already in archive: %s\n", archiveKey)
				}
				return nil
			}
		}
		filePath, skipped, err := downloadVideo(ctx, client, res.Video, opts)
		if err != nil {
			return err
		}
		if filePath == "-" || opts.ToStdout {
			return nil
		}
		if !skipped {
			ppOpts := effectivePostProcOpts(filePath, opts)
			if err := postprocessor.RunPipeline(ctx, &postprocessor.MediaInfo{
				FilePath:     filePath,
				Title:        res.Video.Title,
				ThumbnailURL: res.Video.ThumbnailURL,
				Referer:      res.Video.Referer,
				HTTPClient:   client,
			}, ppOpts); err != nil {
				return err
			}
		}
		return ArchiveRecord(opts.DownloadArchive, archiveKey)

	case extractor.ResultTypeImage:
		if res.Image == nil {
			return fmt.Errorf("image result is missing")
		}
		archiveKey := ArchiveKeyForImage(res.Image)
		if !opts.ToStdout {
			if found, err := ArchiveContains(opts.DownloadArchive, archiveKey); err != nil {
				return fmt.Errorf("failed to read download archive %s: %w", opts.DownloadArchive, err)
			} else if found {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "Already in archive: %s\n", archiveKey)
				}
				return nil
			}
		}
		if err := DownloadImage(ctx, client, res.Image, opts); err != nil {
			return err
		}
		return ArchiveRecord(opts.DownloadArchive, archiveKey)

	case extractor.ResultTypePlaylist:
		if res.Playlist == nil {
			return fmt.Errorf("playlist result is missing")
		}
		return DownloadPlaylist(ctx, client, res.Playlist, opts)

	default:
		return fmt.Errorf("unsupported result type %q", res.Type)
	}
}
