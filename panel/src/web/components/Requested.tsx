import { IconClockPause } from "@tabler/icons-react";
import { Link } from "@tanstack/react-router";
import { requestedId } from "../lib/changes";
import { Banner, ico } from "./ui";

// After a build, redeploy or rollback by someone without deploy.approve: the API only filed a
// request (a 202 with its id). Say so, and link to it. Nothing runs until an admin approves.
export function RequestedNotice({ slug, data }: { slug: string; data: unknown }) {
  const id = requestedId(data);
  if (!id) return null;
  return (
    <Banner tone="info" icon={<IconClockPause {...ico} />}>
      <b>Waiting for approval.</b> A project admin has to approve this before it runs.{" "}
      <Link to="/projects/$slug/approvals/$id" params={{ slug, id }} className="link-inline">
        See the request
      </Link>
    </Banner>
  );
}
