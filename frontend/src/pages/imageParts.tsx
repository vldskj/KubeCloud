import { Plus } from "lucide-react";
import type { FormEvent, ReactNode } from "react";
import { useState } from "react";
import type { CreateImageRequest, Image } from "../api";
import { fill, formatBytes } from "../format";
import { statusTone, useI18n } from "../i18n";
import { Alert, Badge, Button, Empty, Field, Input, Modal, Segmented, Select, Spinner } from "../ui";

// Public images to start from: cloud images that boot with cloud-init on KubeVirt, and the Windows driver ISO.
export const imagePresets: ReadonlyArray<{
  name: string;
  url: string;
  osType?: "linux" | "windows";
  format?: "disk" | "iso";
}> = [
  {
    name: "CirrOS 0.6.2",
    url: "https://download.cirros-cloud.net/0.6.2/cirros-0.6.2-x86_64-disk.img",
  },
  {
    name: "Ubuntu 24.04",
    url: "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img",
  },
  {
    name: "Ubuntu 22.04",
    url: "https://cloud-images.ubuntu.com/jammy/current/jammy-server-cloudimg-amd64.img",
  },
  {
    name: "Debian 12",
    url: "https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2",
  },
  {
    name: "Rocky Linux 9",
    url: "https://dl.rockylinux.org/pub/rocky/9/images/x86_64/Rocky-9-GenericCloud-Base.latest.x86_64.qcow2",
  },
  {
    name: "virtio-win",
    url: "https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso",
    osType: "windows",
    format: "iso",
  },
];

type Source = "url" | "upload";
type Format = "disk" | "iso";

// A name or path that ends in .iso is an install ISO; anything else may still be one, so it stays a choice.
const formatOf = (path: string): Format => (/\.iso$/i.test(path.split(/[?#]/)[0]) ? "iso" : "disk");

// ImageRegisterDialog asks for an image to register; onSubmit is called with a close function to call
// once the image is saved, and with the file to upload when the image comes from one.
export function ImageRegisterDialog({
  title,
  description,
  submitLabel,
  pending,
  error,
  onSubmit,
  onClose,
}: {
  title: string;
  description: string;
  submitLabel: string;
  pending: boolean;
  error: unknown;
  onSubmit: (image: CreateImageRequest, close: () => void, file?: File) => void;
  onClose: () => void;
}) {
  const { t, errorText } = useI18n();
  const [source, setSource] = useState<Source>("url");
  const [preset, setPreset] = useState("");
  const [name, setName] = useState("");
  const [url, setUrl] = useState("");
  const [file, setFile] = useState<File | null>(null);
  const [format, setFormat] = useState<Format>("disk");
  const [osType, setOsType] = useState("linux");
  const valid = name.trim() !== "" && (source === "url" ? url.trim() !== "" : file !== null);

  function choosePreset(value: string) {
    setPreset(value);
    const chosen = imagePresets.find((item) => item.name === value);
    if (chosen) {
      setName(chosen.name);
      setUrl(chosen.url);
      setOsType(chosen.osType ?? "linux");
      setFormat(chosen.format ?? "disk");
    }
  }

  function chooseUrl(value: string) {
    setUrl(value);
    setFormat(formatOf(value));
  }

  function chooseFile(picked: File | null) {
    setFile(picked);
    if (picked) {
      setFormat(formatOf(picked.name));
      if (name.trim() === "") {
        setName(picked.name.replace(/\.(qcow2|img|raw|iso)$/i, ""));
      }
    }
  }

  function submit(event: FormEvent) {
    event.preventDefault();
    if (!valid || pending) {
      return;
    }
    if (source === "upload" && file) {
      onSubmit(
        {
          name: name.trim(),
          osType,
          format,
          source: "upload",
          fileName: file.name,
          fileBytes: file.size,
        },
        onClose,
        file,
      );
    } else {
      onSubmit({ name: name.trim(), sourceUrl: url.trim(), osType, format }, onClose);
    }
  }

  return (
    <Modal
      title={title}
      onClose={onClose}
      footer={
        <>
          <Button onClick={onClose}>{t.cancel}</Button>
          <Button type="submit" form="image-form" variant="primary" icon={Plus} disabled={!valid} loading={pending}>
            {submitLabel}
          </Button>
        </>
      }
    >
      <form id="image-form" className="stack" onSubmit={submit}>
        <p className="muted small" style={{ margin: 0 }}>
          {description}
        </p>
        <Field label={t.imgSourcePick}>
          {() => (
            <Segmented<Source>
              name="image-source"
              label={t.imgSourcePick}
              value={source}
              onChange={setSource}
              options={[
                { value: "url", label: t.imgSourceUrl },
                { value: "upload", label: t.imgSourcePickUpload },
              ]}
            />
          )}
        </Field>
        {source === "url" && (
          <Field label={t.imgPreset}>
            {(id) => (
              <Select id={id} value={preset} onChange={(event) => choosePreset(event.target.value)}>
                <option value="">{t.imgPresetCustom}</option>
                {imagePresets.map((item) => (
                  <option key={item.name} value={item.name}>
                    {item.name}
                  </option>
                ))}
              </Select>
            )}
          </Field>
        )}
        <Field label={t.imgName}>
          {(id) => (
            <Input
              id={id}
              value={name}
              placeholder={t.imgNamePlaceholder}
              onChange={(event) => setName(event.target.value)}
              autoFocus
            />
          )}
        </Field>
        {source === "url" ? (
          <Field label={t.imgUrl}>
            {(id) => (
              <Input
                id={id}
                value={url}
                placeholder={t.imgUrlPlaceholder}
                onChange={(event) => chooseUrl(event.target.value)}
              />
            )}
          </Field>
        ) : (
          <Field label={t.imgFile} hint={t.imgFileFormats}>
            {(id) => (
              <Input
                id={id}
                type="file"
                accept=".qcow2,.img,.raw,.iso"
                onChange={(event) => chooseFile(event.target.files?.[0] ?? null)}
              />
            )}
          </Field>
        )}
        <Field label={t.imgFormat}>
          {(id) => (
            <Select id={id} value={format} onChange={(event) => setFormat(event.target.value as Format)}>
              <option value="disk">{t.imgFormatDisk}</option>
              <option value="iso">{t.imgFormatIso}</option>
            </Select>
          )}
        </Field>
        <Field label={t.imgOs}>
          {(id) => (
            <Select id={id} value={osType} onChange={(event) => setOsType(event.target.value)}>
              <option value="linux">Linux</option>
              <option value="windows">Windows</option>
            </Select>
          )}
        </Field>
        {Boolean(error) && <Alert tone="error">{errorText(error)}</Alert>}
      </form>
    </Modal>
  );
}

export function ImageTable({
  images,
  loading,
  empty,
  usageLabel,
  usage,
  selection,
}: {
  images: Image[];
  loading: boolean;
  empty: string;
  usageLabel?: string;
  usage?: (image: Image) => ReactNode;
  // Checkboxes for picking rows; locked shows them turned off, for images this mode cannot delete.
  selection?: {
    isPicked: (image: Image) => boolean;
    toggle: (image: Image) => void;
    allPicked: boolean;
    toggleAll: () => void;
    locked?: string; // why the rows cannot be picked
  };
}) {
  const { t, statusText } = useI18n();
  // While importing, how far it is, when the cluster says.
  const statusLabel = (image: Image) =>
    image.status === "Uploading" && image.progress != null
      ? fill(t.imgUploadingPct, { n: image.progress })
      : image.status === "Importing" && image.progress != null
        ? fill(image.sourceKind === "snapshot" ? t.imgMakingPct : t.imgImportingPct, { n: image.progress })
        : statusText(image.status);
  const sourceKindText = (image: Image) =>
    image.sourceKind === "snapshot" ? t.imgSourceSnapshot : image.sourceKind === "upload" ? t.imgSourceUpload : t.imgSourceUrl;
  const sourceText = (image: Image) => (image.sourceKind === "url" ? image.sourceUrl : image.sourceName ?? "");
  if (loading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  if (images.length === 0) {
    return <Empty title={empty} />;
  }

  return (
    <div className="table-wrap">
      <table className="table">
        <thead>
          <tr>
            {selection && (
              <th className="col-check">
                <input
                  type="checkbox"
                  aria-label={t.vmSelectAll}
                  title={selection.locked}
                  disabled={Boolean(selection.locked)}
                  checked={!selection.locked && selection.allPicked}
                  onChange={selection.toggleAll}
                />
              </th>
            )}
            <th>{t.name}</th>
            <th>{t.imgOs}</th>
            <th>{t.imgFormat}</th>
            <th>{t.imgInCluster}</th>
            <th className="num">{t.imgSize}</th>
            {usageLabel && <th className="num">{usageLabel}</th>}
            <th>{t.imgSource}</th>
          </tr>
        </thead>
        <tbody>
          {images.map((image) => (
            <tr key={image.id} className={selection?.isPicked(image) ? "is-selected" : undefined}>
              {selection && (
                <td className="col-check">
                  <input
                    type="checkbox"
                    aria-label={fill(t.vmSelect, { name: image.name })}
                    title={selection.locked}
                    disabled={Boolean(selection.locked)}
                    checked={!selection.locked && selection.isPicked(image)}
                    onChange={() => selection.toggle(image)}
                  />
                </td>
              )}
              <td>{image.name}</td>
              <td>{image.osType}</td>
              <td>{image.format === "iso" ? t.imgFormatIso : t.imgFormatDisk}</td>
              <td>
                <div className="cell-main">
                  <span>
                    <Badge tone={statusTone(image.status)} dot>
                      {statusLabel(image)}
                    </Badge>
                  </span>
                  {image.status === "Failed" && image.statusMessage && (
                    <span className="cell-sub" style={{ color: "var(--c-error)" }}>
                      {fill(t.imgFailedReason, { reason: image.statusMessage })}
                    </span>
                  )}
                </div>
              </td>
              <td className="num">{image.virtualSizeBytes ? formatBytes(image.virtualSizeBytes) : <span className="muted">{t.imgSizeUnknown}</span>}</td>
              {usageLabel && <td className="num">{usage?.(image)}</td>}
              <td className="cell-sub" style={{ maxWidth: 320, overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }} title={sourceText(image)}>
                <strong>{sourceKindText(image)}</strong> {sourceText(image)}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
