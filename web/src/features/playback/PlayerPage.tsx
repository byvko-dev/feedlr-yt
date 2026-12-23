import { useRouter } from "@tanstack/react-router";
import { useRef } from "react";
import { Metadata } from "@/app/Metadata";
import { safeReturn } from "@/features/auth/passkeys";
import { ApiError } from "@/lib/api/client";
import { useMediaDetail } from "@/lib/api/queries";
import { usePlayerEscape } from "@/lib/browser/usePlayerEscape";
import { PlayerHeader } from "./PlayerToolbar";
import { PodcastPlayer } from "./PodcastPlayer";
import { VideoStage, YouTubePlayer } from "./YouTubePlayer";

export function PlayerPage({ mediaId, returnTo = "/app" }: { mediaId: string; returnTo?: string }) {
  const detail = useMediaDetail(mediaId);
  const router = useRouter();
  const closing = useRef(false);
  function close() {
    // Escape and the toolbar can both fire before the browser finishes going back.
    if (closing.current) {
      return;
    }
    if (router.history.canGoBack()) {
      closing.current = true;
      router.history.back();
    } else {
      void router.navigate({ to: safeReturn(returnTo), replace: true });
    }
  }
  usePlayerEscape(close);
  if (!detail.data) {
    const error =
      detail.error instanceof ApiError && detail.error.code !== "request_failed"
        ? detail.error.message
        : "This item could not load.";
    return (
      <article className="playback-page playback-video">
        <PlayerHeader returnTo={returnTo} onClose={close} loading={detail.isPending} />
        <VideoStage
          loading={detail.isPending}
          error={detail.isError ? error : undefined}
          onRetry={() => {
            void detail.refetch();
          }}
        />
      </article>
    );
  }
  const { item } = detail.data;
  return (
    <>
      <Metadata
        title={item.title}
        description={item.description}
        image={item.artworkUrl}
        author={item.channel.title}
        durationSeconds={item.durationSeconds}
        kind="video.episode"
      />
      {item.kind === "podcast" ? (
        <PodcastPlayer key={mediaId} detail={detail.data} returnTo={returnTo} onClose={close} />
      ) : (
        <YouTubePlayer key={mediaId} detail={detail.data} returnTo={returnTo} onClose={close} />
      )}
    </>
  );
}
