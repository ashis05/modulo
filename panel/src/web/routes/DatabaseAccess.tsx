import { IconKey } from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import type { ReactNode } from "react";
import { DbAccessList } from "../components/DbAccessList";
import { Empty, ErrorBanner, ico, PageHeader, Skeleton } from "../components/ui";
import { dbAccessQuery } from "../lib/queries";

// The "Access" section (roles and desktop access). It shows the same list the Connect page
// carries, on its own page.
export function DatabaseAccess({ slug, db }: { slug: string; db: string }) {
  const q = useQuery(dbAccessQuery(slug, db));
  const page = (body: ReactNode) => (
    <div className="db-page">
      <PageHeader
        label={`${db} · logins`}
        title="Access"
        sub={
          <span>
            Who has a desktop login, and when their access window is open. Passwords are never
            shown.
          </span>
        }
      />
      {body}
    </div>
  );
  if (q.isError) return page(<ErrorBanner error={q.error} retry={() => void q.refetch()} />);
  if (q.isPending) return page(<Skeleton w="100%" h={160} />);
  if (!q.data.all) {
    return page(
      <Empty icon={<IconKey {...ico} className="ico lg" />} title="Your own login is on Connect">
        Owners and admins see everyone's logins here. You can open and close your own access on{" "}
        <Link to="/projects/$slug/databases/$db/connect" params={{ slug, db }} className="link">
          Connect
        </Link>
        .
      </Empty>,
    );
  }
  return page(<DbAccessList slug={slug} db={db} state={q.data} heading={false} />);
}
