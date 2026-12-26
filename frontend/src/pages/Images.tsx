import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Plus, Search, Trash2 } from "lucide-react";
import { useState } from "react";
import { api, imageUploadPath } from "../api";
import { startUpload, useUploads } from "../uploads";
import type { CreateImageRequest, Image } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { keys, useImages, useVMs } from "../app/queries";
import { fill } from "../format";
import { useI18n } from "../i18n";
import { Alert, Breadcrumbs, Button, Input, ListCard, Tabs, useSelection } from "../ui";
import { ImageRegisterDialog, ImageTable } from "./imageParts";
import { BulkDeleteDialog, useDeleteFailureText } from "./listParts";

type Scope = "project" | "public";

export function Images() {
  const { t, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const queryClient = useQueryClient();
  const failureText = useDeleteFailureText();
  const images = useImages(projectId);
  const vms = useVMs(projectId);
  const [scope, setScope] = useState<Scope>("project");
  const [search, setSearch] = useState("");
  const [registering, setRegistering] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState("");
  const invalidate = () => queryClient.invalidateQueries({ queryKey: keys.images(projectId) });
  const uploads = useUploads();
  const create = useMutation({
    mutationFn: ({ image, file }: { image: CreateImageRequest; reset: () => void; file?: File }) =>
      file
        ? startUpload(file, (header) => api.createImage(projectId, { ...image, header }), (id) => imageUploadPath(projectId, id), () => void invalidate())
        : api.createImage(projectId, image),
    onSuccess: (_, { reset }) => {
      reset();
      void invalidate();
    },
  });

  const all = images.data ?? [];
  const inScope = (value: Scope) => all.filter((image) => image.scope === value);
  const query = search.trim().toLowerCase();
  const visible = inScope(scope).filter((image) => !query || image.name.toLowerCase().includes(query));
  const isPublic = scope === "public";
  // Public images are deleted in admin mode, so only project images can be picked here.
  const selection = useSelection(isPublic ? [] : visible, (image) => image.id);
  // VM counts in this project; the API only counts across projects for admins.
  const used = (image: Image) => (vms.data ?? []).filter((vm) => vm.imageId === image.id).length;

  return (
    <>
      <Breadcrumbs crumbs={[{ label: projectName, to: projectPath(projectId) }, { label: t.navImages }]} />
      {images.isError && <Alert tone="error">{errorText(images.error)}</Alert>}
      {deleteError && <Alert tone="error">{deleteError}</Alert>}
      {uploads.length > 0 && <Alert tone="warning">{t.imgUploadKeepTab}</Alert>}
      <ListCard
        title={t.imgTitle}
        count={images.isSuccess ? all.length : undefined}
        description={t.imgSubtitle}
        actions={
          <>
            {/* Whether an image is in use is only known once the VM list is in. */}
            <Button
              icon={Trash2}
              disabled={selection.picked.length === 0 || !vms.isSuccess}
              onClick={() => {
                setDeleteError("");
                setDeleting(true);
              }}
            >
              {t.delete}
            </Button>
            <Button
              variant="primary"
              icon={Plus}
              disabled={isPublic}
              title={isPublic ? t.imgPublicReadOnly : undefined}
              onClick={() => setRegistering(true)}
            >
              {t.imgRegister}
            </Button>
          </>
        }
        filters={
          <div className="toolbar-search row" style={{ flexWrap: "nowrap" }}>
            <Search size={16} className="muted" aria-hidden />
            <Input type="search" aria-label={t.imgSearch} placeholder={t.imgSearch} value={search} onChange={(event) => setSearch(event.target.value)} />
          </div>
        }
        tabs={
          <Tabs
            label={t.imgTabs}
            value={scope}
            onChange={setScope}
            tabs={[
              { value: "project", label: `${t.imgProject} ${inScope("project").length}` },
              { value: "public", label: `${t.imgPublic} ${inScope("public").length}` },
            ]}
          />
        }
        selected={selection.picked.length > 0 ? fill(t.selectedCount, { n: selection.picked.length }) : undefined}
      >
        {isPublic && (
          <div className="list-card-note">
            <Alert tone="info">{t.imgPublicReadOnly}</Alert>
          </div>
        )}
        <ImageTable
          images={visible}
          loading={images.isLoading}
          empty={query ? t.noMatch : isPublic ? t.imgPublicEmpty : t.imgProjectEmpty}
          usageLabel={t.imgInUse}
          usage={used}
          selection={{ ...selection, locked: isPublic ? t.imgPublicReadOnly : undefined }}
        />
      </ListCard>

      {registering && (
        <ImageRegisterDialog
          title={t.imgRegisterProject}
          description={fill(t.imgRegisterProjectDesc, { project: projectName })}
          submitLabel={t.imgRegister}
          pending={create.isPending}
          error={create.error}
          onSubmit={(image, close, file) => create.mutate({ image, reset: close, file })}
          onClose={() => {
            // Closing while saving would let the save's success close a dialog opened again.
            if (!create.isPending) {
              create.reset();
              setRegistering(false);
            }
          }}
        />
      )}

      {deleting && (
        <BulkDeleteDialog
          noun={t.nounImage}
          message={t.imgDeleteMessage}
          picks={selection.picked.map((image) => {
            const n = used(image);
            return { id: image.id, name: image.name, detail: image.osType, skip: n > 0 ? fill(t.imgSkipVms, { n }) : undefined };
          })}
          skipTitle={t.imgSkipTitle}
          skipBody={t.imgSkipBody}
          remove={(pick) => api.deleteImage(projectId, pick.id)}
          onClose={() => setDeleting(false)}
          onDone={(failures) => {
            setDeleting(false);
            setDeleteError(failureText(failures));
            selection.clear();
            void invalidate();
          }}
        />
      )}
    </>
  );
}
