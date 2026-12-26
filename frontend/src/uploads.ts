import { useSyncExternalStore } from "react";
import type { Image } from "./api";

// Uploads of image files that this tab is sending. They live outside any screen, so that moving to another
// screen does not stop them; closing the tab does.

export type Upload = { imageId: string; name: string };

let uploads: Upload[] = [];
const listeners = new Set<() => void>();

function publish(next: Upload[]) {
  uploads = next;
  listeners.forEach((listener) => listener());
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

// Leaving the page while a file is on its way would cut it off.
function warnOnLeave(event: BeforeUnloadEvent) {
  event.preventDefault();
}

export function useUploads(): Upload[] {
  return useSyncExternalStore(subscribe, () => uploads);
}

async function firstBytes(file: File): Promise<string> {
  const bytes = new Uint8Array(await file.slice(0, 512).arrayBuffer());
  let binary = "";
  bytes.forEach((b) => (binary += String.fromCharCode(b)));
  return btoa(binary);
}

// startUpload registers an image for file with register, which gets the file's first bytes, then sends the
// file to uploadPath(image ID) in the background. It resolves with the registered image; onDone runs when the
// file has been sent or the upload broke off (the image then shows Failed).
export async function startUpload(
  file: File,
  register: (header: string) => Promise<Image>,
  uploadPath: (imageId: string) => string,
  onDone: () => void,
): Promise<Image> {
  const image = await register(await firstBytes(file));
  const entry: Upload = { imageId: image.id, name: image.name };
  if (uploads.length === 0) {
    window.addEventListener("beforeunload", warnOnLeave);
  }
  publish([...uploads, entry]);
  const finish = () => {
    publish(uploads.filter((item) => item !== entry));
    if (uploads.length === 0) {
      window.removeEventListener("beforeunload", warnOnLeave);
    }
    onDone();
  };
  // XMLHttpRequest streams a File without reading it into memory; the API records the progress.
  const request = new XMLHttpRequest();
  request.open("PUT", uploadPath(image.id));
  request.setRequestHeader("Content-Type", "application/octet-stream");
  request.onloadend = finish;
  request.send(file);
  return image;
}
