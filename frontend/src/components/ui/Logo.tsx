interface LogoProps {
  size?: number;
  className?: string;
}

/** The k8sCenter hexagon mark. Also served as public/favicon.svg; keep the two in step. */
export function Logo({ size = 24, className }: LogoProps) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 28 28"
      fill="none"
      aria-hidden="true"
      className={className ?? "text-brand"}
    >
      <path
        d="M14 2L3 8.5V19.5L14 26L25 19.5V8.5L14 2Z"
        stroke="currentColor"
        strokeWidth="1.5"
      />
      <circle cx="14" cy="14" r="4" fill="currentColor" opacity="0.8" />
      <circle cx="14" cy="6" r="1.5" fill="currentColor" />
      <circle cx="7" cy="18" r="1.5" fill="currentColor" />
      <circle cx="21" cy="18" r="1.5" fill="currentColor" />
    </svg>
  );
}
