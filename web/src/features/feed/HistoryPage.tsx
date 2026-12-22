import { Page, PageLoading, RequestError, SourceNavigation } from "@/app/Page";
import { MediaGrid } from "@/components/media/MediaCard";
import { EmptyState } from "@/components/ui";
import { ApiError } from "@/lib/api/client";
import { useHistory } from "@/lib/api/queries";
import type { MediaSource } from "@/lib/api/types";

export function HistoryPage({ source }: { source: MediaSource }) {
  const { data, isPending, isPlaceholderData, error, refetch } = useHistory(source);
  return (
    <Page
      title="Recently played"
      description="Your recently played videos and podcast episodes."
      showDescription={false}
    >
      <SourceNavigation source={source} to="/app/recent" />
      {isPending ? (
        <PageLoading />
      ) : error && (!data || (error instanceof ApiError && error.status < 500)) ? (
        <RequestError error={error} retry={() => void refetch()} />
      ) : data?.items.length ? (
        <MediaGrid
          items={data.items}
          returnTo={`/app/recent?source=${source}`}
          busy={isPlaceholderData}
        />
      ) : (
        <EmptyState title="No history" />
      )}
    </Page>
  );
}
