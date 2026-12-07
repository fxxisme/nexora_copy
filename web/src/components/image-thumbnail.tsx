"use client";

import { cn } from "@/lib/utils";

type ImageThumbnailProps = {
  src: string;
  alt?: string;
  className?: string;
  imageClassName?: string;
};

export function ImageThumbnail({ src, alt = "", className, imageClassName }: ImageThumbnailProps) {
  return (
    <span className={cn("block overflow-hidden bg-stone-100", className)}>
      <img
        src={src}
        alt={alt}
        className={cn("h-full w-full object-cover", imageClassName)}
        loading="lazy"
        decoding="async"
      />
    </span>
  );
}
