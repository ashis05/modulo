import { MutationCache, QueryCache, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "@tanstack/react-router";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { ToastProvider } from "./components/Toast";
import { ApiFailure } from "./lib/errors";
import {
  handleSessionError,
  markSessionEstablished,
  type SessionSearch,
  type SessionTarget,
  sessionHref,
} from "./lib/session";
import { router } from "./router";
import "./styles/app.css";

const goTo = (to: SessionTarget, search?: SessionSearch) => {
  // Already there: don't stack redirects.
  if (router.state.location.pathname === to) return;
  // History, not router.navigate: /signin has no typed search (reason is read by the page itself).
  router.history.push(sessionHref(to, search));
};

const queryClient = new QueryClient({
  queryCache: new QueryCache({
    onSuccess: (_data, query) => {
      if (query.queryKey[0] === "me") markSessionEstablished();
    },
    onError: (err) => handleSessionError(err, goTo),
  }),
  mutationCache: new MutationCache({ onError: (err) => handleSessionError(err, goTo) }),
  defaultOptions: {
    queries: {
      // A 4xx won't change by asking again.
      retry: (count, err) => !(err instanceof ApiFailure) && count < 2,
      refetchOnWindowFocus: true,
    },
  },
});

const root = document.getElementById("root");
if (!root) throw new Error("#root missing from index.html");

createRoot(root).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <ToastProvider>
        <RouterProvider router={router} context={{ queryClient }} />
      </ToastProvider>
    </QueryClientProvider>
  </StrictMode>,
);
