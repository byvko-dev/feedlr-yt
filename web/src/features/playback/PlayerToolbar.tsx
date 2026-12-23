import {
  ArrowLeftIcon,
  BookmarkIcon,
  ListBulletIcon,
  PlayCircleIcon,
  ShareIcon,
  TvIcon,
} from "@heroicons/react/24/outline";
import { Link } from "@tanstack/react-router";
import { type ReactNode, useState } from "react";
import { toast } from "sonner";
import { PlaylistPicker } from "@/components/media/PlaylistPicker";
import { Button, Dialog, Field, Input, Menu, type MenuAction, Skeleton } from "@/components/ui";
import { safeReturn } from "@/features/auth/passkeys";
import { useWatchLater } from "@/lib/api/queries";
import type { MediaDetail } from "@/lib/api/types";
import type { VideoSnapshot } from "./adapters/runtime";
import { useFullscreenElement } from "./adapters/usePlayback";

export interface PlayerProps {
  detail: MediaDetail;
  returnTo?: string;
  onClose: () => void;
}

export interface PlayerToolbarProps extends PlayerProps {
  saved: boolean;
  saving?: boolean;
  onSave: () => void;
  onPlaylists: () => void;
  onShare: () => void;
  tv?: Pick<VideoSnapshot, "tvOnline" | "tvSending" | "tvScreenName" | "ready" | "switching">;
  onSendToTV?: () => void;
  onUseFeedlr?: () => void;
  portalTarget?: HTMLElement | null;
}
export function PlayerToolbarView({
  detail,
  returnTo,
  onClose,
  saved,
  saving = false,
  onSave,
  onPlaylists,
  onShare,
  tv,
  onSendToTV,
  onUseFeedlr,
  portalTarget,
}: PlayerToolbarProps) {
  const { item, authenticated } = detail;
  const items: MenuAction[] = [
    {
      id: "watch-later",
      label: saving ? "Saving…" : saved ? "Remove from Watch Later" : "Save to Watch Later",
      disabled: !authenticated || saving,
      checked: saved,
      pending: saving,
      icon: <BookmarkIcon aria-hidden="true" />,
      onSelect: onSave,
    },
    {
      id: "playlist",
      label: "Add to playlist",
      disabled: !authenticated,
      icon: <ListBulletIcon aria-hidden="true" />,
      onSelect: onPlaylists,
    },
    { id: "share", label: "Share", icon: <ShareIcon aria-hidden="true" />, onSelect: onShare },
  ];
  if (authenticated && onUseFeedlr) {
    items.push({
      id: "feedlr",
      label: "Use Feedlr player",
      icon: <PlayCircleIcon aria-hidden="true" />,
      onSelect: onUseFeedlr,
    });
  }
  if (item.kind === "youtube" && tv?.tvOnline && authenticated) {
    items.push({
      id: "tv",
      label: tv.tvSending
        ? "Sending to TV…"
        : `Send to TV${tv.tvScreenName ? ` (${tv.tvScreenName})` : ""}`,
      disabled: tv.tvSending || !tv.ready || tv.switching,
      pending: tv.tvSending,
      icon: <TvIcon aria-hidden="true" />,
      onSelect: onSendToTV,
    });
  }
  return (
    <PlayerHeader item={item} returnTo={returnTo} onClose={onClose}>
      <Menu
        label="Player actions"
        items={items}
        iconOnly
        className="playback-actions"
        buttonClassName="playback-menu-trigger"
        portalTarget={portalTarget}
      />
    </PlayerHeader>
  );
}

export function PlayerHeader({
  item,
  returnTo = "/app",
  onClose,
  loading,
  children,
}: Pick<PlayerProps, "returnTo" | "onClose"> & {
  item?: MediaDetail["item"];
  loading?: boolean;
  children?: ReactNode;
}) {
  return (
    <header className="playback-toolbar">
      <div className="playback-identity">
        <Link
          className="playback-back"
          to={safeReturn(returnTo)}
          aria-label="Close player"
          onClick={(event) => {
            if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) {
              return;
            }
            event.preventDefault();
            onClose();
          }}
        >
          <ArrowLeftIcon aria-hidden="true" />
        </Link>
        <div className="playback-identity-copy">
          {loading && (
            <>
              <Skeleton className="max-w-sm w-3/4 min-h-3.5" />
              <Skeleton className="max-w-36 w-2/5 min-h-3 mt-1" />
            </>
          )}
          {item?.kind === "youtube" && (
            <span className="playback-toolbar-title" title={item.title}>
              {item.title}
            </span>
          )}
          {item && (
            <Link
              className="playback-channel"
              to="/channel/$channelId"
              params={{ channelId: item.channel.id }}
              title={item.channel.title}
            >
              {item.channel.title}
            </Link>
          )}
        </div>
      </div>
      {children}
    </header>
  );
}

export function PlayerToolbar({
  detail,
  returnTo,
  onClose,
  tv,
  onSendToTV,
  onUseFeedlr,
}: PlayerProps & Pick<PlayerToolbarProps, "tv" | "onSendToTV" | "onUseFeedlr">) {
  const [playlistsOpen, setPlaylistsOpen] = useState(false);
  const [shareOpen, setShareOpen] = useState(false);
  const [copyError, setCopyError] = useState("");
  const membership = useWatchLater(detail.item.id);
  const fullscreen = useFullscreenElement();
  const link = new URL(`/video/${encodeURIComponent(detail.item.id)}`, window.location.origin).href;
  async function share() {
    try {
      if (navigator.share) {
        await navigator.share({ title: detail.item.title, url: link });
      } else {
        await navigator.clipboard.writeText(link);
        toast.success("Link copied");
      }
    } catch (error) {
      if (error instanceof Error && error.name === "AbortError") {
        return;
      }
      setCopyError("");
      setShareOpen(true);
    }
  }
  async function copy() {
    try {
      await navigator.clipboard.writeText(link);
      setCopyError("");
      toast.success("Link copied");
      setShareOpen(false);
    } catch {
      setCopyError("Select the link and copy it with your browser.");
    }
  }
  return (
    <>
      <PlayerToolbarView
        detail={detail}
        returnTo={returnTo}
        onClose={onClose}
        saved={detail.item.inWatchLater}
        saving={membership.pending}
        onSave={() => {
          void membership.setPresent(!detail.item.inWatchLater).catch(() => undefined);
        }}
        onPlaylists={() => setPlaylistsOpen(true)}
        onShare={() => {
          void share();
        }}
        tv={tv}
        onSendToTV={onSendToTV}
        onUseFeedlr={onUseFeedlr}
        portalTarget={fullscreen}
      />
      {detail.authenticated && (
        <PlaylistPicker
          mediaId={detail.item.id}
          open={playlistsOpen}
          onClose={() => setPlaylistsOpen(false)}
          portalTarget={fullscreen}
        />
      )}
      <Dialog
        open={shareOpen}
        onClose={() => setShareOpen(false)}
        title="Share"
        portalTarget={fullscreen}
        footer={
          <Button
            onClick={() => {
              void copy();
            }}
          >
            Copy link
          </Button>
        }
      >
        <Field label="Link" error={copyError || undefined}>
          <Input readOnly value={link} onFocus={(event) => event.currentTarget.select()} />
        </Field>
      </Dialog>
    </>
  );
}
