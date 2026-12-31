const drawings = {
  assistant:
    "M12 4H6a3 3 0 0 0-3 3v14l5-4h10a3 3 0 0 0 3-3v-3 M18 2q.5 3.5 4 4-3.5.5-4 4-.5-3.5-4-4 3.5-.5 4-4Z",
  close: "M6 6l12 12M6 18 18 6",
  expand: "M14 4h6v6m0-6-7 7m-3 9H4v-6m0 6 7-7",
  plus: "M5 12h14M12 5v14",
  send: "M12 20V4M5 11l7-7 7 7",
  cluster: "m12 3 9 5-9 5-9-5 9-5Zm-9 9 9 5 9-5M3 16l9 5 9-5",
  arrow: "M4 12h15m-6-6 6 6-6 6",
  search: "M17 10.5a6.5 6.5 0 1 1-13 0 6.5 6.5 0 0 1 13 0Zm-2 4.5 6 6",
  history: "M3 11a9 9 0 1 1 2 7M3 4v7h7m2-4v6l3 2",
  trash: "M4 6h16M9 6V3h6v3M6 6l1 15h10l1-15m-8 4v7m4-7v7",
};
export function Glyph({
  name,
  size = 17,
}: {
  name: keyof typeof drawings;
  size?: number;
}) {
  return (
    <svg
      aria-hidden="true"
      width={size}
      height={size}
      className="shrink-0"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.7"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <path d={drawings[name]} />
    </svg>
  );
}
export const iconButton =
  "inline-flex size-8 shrink-0 cursor-pointer items-center justify-center rounded-lg text-text-secondary transition-colors hover:bg-hover hover:text-text-primary focus-visible:outline-2 focus-visible:outline-accent";
