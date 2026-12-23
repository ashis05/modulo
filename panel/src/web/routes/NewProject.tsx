import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useState } from "react";
import { useToast } from "../components/Toast";
import { Backlink, Btn, Field, PageHeader, Rise, TextInput } from "../components/ui";
import { api, unwrap } from "../lib/api";
import { ApiFailure, errorMessage } from "../lib/errors";
import { slugError, slugify } from "../lib/slug";
import { useTitle } from "../lib/title";

export function NewProject() {
  useTitle("New project");
  const qc = useQueryClient();
  const navigate = useNavigate();
  const toast = useToast();
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [slugTouched, setSlugTouched] = useState(false);

  const create = useMutation({
    mutationFn: () => unwrap(api.projects.$post({ json: { name: name.trim(), slug } })),
    onSuccess: async (p) => {
      await qc.invalidateQueries({ queryKey: ["projects"] });
      toast(`Project ${p.name} created`);
      await navigate({ to: "/projects/$slug", params: { slug: p.slug } });
    },
  });

  const taken = create.error instanceof ApiFailure && create.error.code === "slug_taken";
  const local = slug ? slugError(slug) : null;
  const slugProblem = taken ? errorMessage(create.error) : local;
  const otherError = create.error && !taken ? errorMessage(create.error) : null;

  return (
    <div className="pg">
      <Backlink to="/projects">Projects</Backlink>
      <PageHeader label="projects" title="New project" />
      <Rise i={1}>
        <form
          className="card pad"
          style={{ maxWidth: 560 }}
          onSubmit={(e) => {
            e.preventDefault();
            if (name.trim() && slug && !local) create.mutate();
          }}
        >
          <div className="stack" style={{ gap: 16 }}>
            <Field label="Name">
              <TextInput
                value={name}
                maxLength={80}
                placeholder="My side projects"
                autoFocus
                onChange={(e) => {
                  setName(e.target.value);
                  if (!slugTouched) setSlug(slugify(e.target.value));
                  create.reset();
                }}
              />
            </Field>
            <Field
              label="Slug"
              error={!!slugProblem}
              hint={slugProblem ?? "Used in URLs and network names. It can't be changed later."}
            >
              <TextInput
                mono
                value={slug}
                maxLength={40}
                error={!!slugProblem}
                onChange={(e) => {
                  setSlugTouched(true);
                  setSlug(e.target.value);
                  create.reset();
                }}
              />
            </Field>
            <p className="muted sm">
              You'll be the owner. You can invite people once it's created.
            </p>
            {otherError && (
              <p className="sm" role="alert" style={{ color: "var(--bad)" }}>
                {otherError}
              </p>
            )}
            <div className="row">
              <Btn
                type="submit"
                kind="primary"
                loading={create.isPending}
                disabled={!name.trim() || !slug || !!local}
              >
                Create project
              </Btn>
              <Btn kind="ghost" onClick={() => void navigate({ to: "/projects" })}>
                Cancel
              </Btn>
            </div>
          </div>
        </form>
      </Rise>
    </div>
  );
}
