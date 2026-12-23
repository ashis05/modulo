import { IconLock } from "@tabler/icons-react";
import type { ReactNode } from "react";
import { Empty, ico, Skeleton } from "./ui";

// The route-level twin of a locked sidebar item: a person who types the URL of a section their
// role can't open gets the same lock and reason, not a 403 banner. The API still
// refuses; this only explains.
export function SectionGate({
  allowed,
  loading,
  title,
  needs,
  children,
}: {
  allowed: boolean;
  loading?: boolean;
  title: string;
  needs?: string;
  children: ReactNode;
}) {
  if (loading) return <Skeleton w="100%" h={160} />;
  if (allowed) return <>{children}</>;
  return (
    <Empty
      icon={<IconLock {...ico} className="ico lg" />}
      title={`${title} needs the ${needs ?? "right"} role`}
    >
      You can see that this section exists, but your role in this project can't open it. Ask a
      project admin if you need access.
    </Empty>
  );
}
