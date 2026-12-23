import { PlayIcon } from "@heroicons/react/24/solid";
import type { Ref } from "react";
import { Button } from "@/components/ui";
import { usePlaybackNotifications } from "@/lib/browser/usePlaybackNotifications";
import type { VideoActions, VideoSnapshot } from "./adapters/runtime";
import { useVideoPlayback } from "./adapters/usePlayback";
import { type PlayerProps, PlayerToolbar } from "./PlayerToolbar";
import "./playback.css";

export function YouTubePlayerView({
  title,
  artworkUrl,
  snapshot,
  actions,
  rootRef,
}: {
  title: string;
  artworkUrl?: string;
  snapshot: VideoSnapshot;
  actions: VideoActions;
  rootRef?: Ref<HTMLFieldSetElement>;
}) {
  usePlaybackNotifications(snapshot);
  return (
    <>
      <h1 className="sr-only">{title}</h1>
      <VideoStage
        artworkUrl={artworkUrl}
        rootRef={rootRef}
        loading={snapshot.loading}
        error={snapshot.error}
        onRetry={actions.retry}
        onPlay={snapshot.blocked ? actions.play : undefined}
      />
    </>
  );
}

export function VideoStage({
  artworkUrl,
  rootRef,
  loading,
  error,
  onRetry,
  onPlay,
}: {
  artworkUrl?: string;
  rootRef?: Ref<HTMLFieldSetElement>;
  loading: boolean;
  error?: string;
  onRetry: () => void;
  onPlay?: () => void;
}) {
  const action = error ? onRetry : onPlay;
  return (
    <section
      className="playback-video-stage"
      aria-label="Video player"
      aria-busy={loading || undefined}
      tabIndex={-1}
    >
      <fieldset
        ref={rootRef}
        className="playback-video-engine"
        aria-label="Playback controls"
        tabIndex={-1}
        inert={loading || !!action}
      />
      {(loading || onPlay) && !error && (
        <div className="playback-stage-loading">
          {artworkUrl && (
            <img
              src={artworkUrl}
              alt=""
              onError={(event) => {
                event.currentTarget.hidden = true;
              }}
            />
          )}
          {!action && <span className="ui-spinner" role="status" aria-label="Loading video" />}
        </div>
      )}
      {action && (
        <div className="playback-stage-prompt">
          {error && <p role="alert">{error}</p>}
          <Button
            variant={error ? "secondary" : "primary"}
            size="lg"
            onClick={(event) => {
              event.currentTarget.closest("section")?.focus({ preventScroll: true });
              action();
            }}
          >
            {!error && <PlayIcon aria-hidden="true" />}
            {error ? "Try again" : "Play video"}
          </Button>
        </div>
      )}
    </section>
  );
}

export function YouTubePlayer(props: PlayerProps) {
  const playback = useVideoPlayback(props.detail);
  return (
    <article className="playback-page playback-video">
      <PlayerToolbar
        {...props}
        tv={playback.snapshot}
        onSendToTV={playback.actions.sendToTV}
        onUseFeedlr={
          playback.snapshot.mode === "iframe" && !playback.snapshot.switching
            ? playback.actions.retry
            : undefined
        }
      />
      <YouTubePlayerView
        title={props.detail.item.title}
        artworkUrl={props.detail.item.artworkUrl}
        snapshot={playback.snapshot}
        actions={playback.actions}
        rootRef={playback.root}
      />
    </article>
  );
}
