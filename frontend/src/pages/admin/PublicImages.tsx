import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Plus, Search, Trash2 } from "lucide-react";
import { useState } from "react";
import { api, imageUploadPath } from "../../api";
import { startUpload, useUploads } from "../../uploads";
import type { CreateImageRequest, Image } from "../../api";
import { BUSY_REFRESH_MS, keys } from "../../app/queries";
import { fill } from "../../format";
import { useI18n } from "../../i18n";
import { Alert, Button, Input, ListCard, useSelection } from "../../ui";
import { ImageRegisterDialog, ImageTable } from "../imageParts";
import { BulkDeleteDialog, useDeleteFailureText } from "../listParts";

export function PublicImages() {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const [search, setSearch] = useState("");
  const [registering, setRegistering] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState("");
  const failureText = useDeleteFailureText();
  const images = useQuery({
    queryKey: keys.adminImages,
    queryFn: api.admin.images,
    refetchInterval: (query) => ((query.state.data ?? []).some((image: Image) => (image.status === "Importing" || image.status === "Uploading")) ? BUSY_REFRESH_MS : false),
  });
  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: keys.adminImages });
    // Every project lists public images.
    void queryClient.invalidateQueries({ queryKey: ["images"] });
  };
  const uploads = useUploads();
  const create = useMutation({
    mutationFn: ({ image, file }: { image: CreateImageRequest; reset: () => void; file?: File }) =>
      file
        ? startUpload(file, (header) => api.admin.createImage({ ...image, header }), (id) => imageUploadPath(null, id), () => void invalidate())
        : api.admin.createImage(image),
    onSuccess: (_, { reset }) => {
      reset();
      invalidate();
    },
  });

  const all = images.data ?? [];
  const query = search.trim().toLowerCase();
  const visible = all.filter((image) => !query || image.name.toLowerCase().includes(query));
  const selection = useSelection(visible, (image) => image.id);

  return (
    <>
      {images.isError && <Alert tone="error">{errorText(images.error)}</Alert>}
      {deleteError && <Alert tone="error">{deleteError}</Alert>}
      {uploads.length > 0 && <Alert tone="warning">{t.imgUploadKeepTab}</Alert>}
      <ListCard
        title={t.adminPublicTitle}
        count={images.isSuccess ? all.length : undefined}
        description={t.adminPublicSubtitle}
        actions={
          <>
            <Button
              icon={Trash2}
              disabled={selection.picked.length === 0}
              onClick={() => {
                setDeleteError("");
                setDeleting(true);
              }}
            >
              {t.delete}
            </Button>
            <Button variant="primary" icon={Plus} onClick={() => setRegistering(true)}>
              {t.imgRegisterPublic}
            </Button>
          </>
        }
        filters={
          <div className="toolbar-search row" style={{ flexWrap: "nowrap" }}>
            <Search size={16} className="muted" aria-hidden />
            <Input
              type="search"
              aria-label={t.adminPublicSearch}
              placeholder={t.adminPublicSearch}
              value={search}
              onChange={(event) => setSearch(event.target.value)}
            />
          </div>
        }
        selected={selection.picked.length > 0 ? fill(t.selectedCount, { n: selection.picked.length }) : undefined}
      >
        <ImageTable
          images={visible}
          loading={images.isLoading}
          empty={query ? t.noMatch : t.imgPublicEmpty}
          usageLabel={t.adminPublicInUse}
          usage={(image) => image.vmCount ?? 0}
          selection={selection}
        />
      </ListCard>
      {registering && (
        <ImageRegisterDialog
          title={t.imgRegisterPublic}
          description={t.imgRegisterPublicDesc}
          submitLabel={t.imgRegisterPublic}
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
            const n = image.vmCount ?? 0;
            return { id: image.id, name: image.name, detail: image.osType, skip: n > 0 ? fill(t.imgSkipVms, { n }) : undefined };
          })}
          skipTitle={t.imgSkipTitle}
          skipBody={t.imgSkipBody}
          remove={(pick) => api.admin.deleteImage(pick.id)}
          onClose={() => setDeleting(false)}
          onDone={(failures) => {
            setDeleting(false);
            setDeleteError(failureText(failures));
            selection.clear();
            invalidate();
          }}
        />
      )}
    </>
  );
}
