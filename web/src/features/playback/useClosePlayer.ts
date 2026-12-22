import { useRouter } from "@tanstack/react-router";
import { safeReturn } from "@/features/auth/passkeys";

export function useClosePlayer(returnTo: string) {
  const router = useRouter();
  return () => {
    // Only an existing router entry has the original page's scroll position.
    if (router.history.canGoBack()) {
      router.history.back();
    } else {
      void router.navigate({ to: safeReturn(returnTo), replace: true });
    }
  };
}
