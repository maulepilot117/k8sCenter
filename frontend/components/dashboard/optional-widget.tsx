import { type ComponentType, useState } from "react";
import {
  DeferredPanel,
  type PanelLoader,
} from "@/components/ui/DeferredPanel.tsx";
import { registerWidget } from "@/lib/dashboard/registry.ts";
import type { WidgetDef, WidgetProps } from "@/lib/dashboard/types.ts";

const loaders = new Map<string, PanelLoader<WidgetProps>>();
export function registerOptional(
  metadata: Omit<WidgetDef, "render">,
  load: PanelLoader<WidgetProps>,
) {
  let loaded: ComponentType<WidgetProps> | undefined;
  const resolve = async () => {
    const module = await load();
    loaded = module.default;
    return module;
  };
  registerWidget({
    ...metadata,
    render: (props) => (
      <OptionalCard
        key={metadata.id}
        ready={loaded}
        load={resolve}
        title={metadata.title}
        props={props}
      />
    ),
  });
  loaders.set(metadata.id, resolve);
}

// Resolve once per mount. A background refresh must not replace the
// DeferredPanel with a direct child and silently reset a live widget.
function OptionalCard({
  ready,
  load,
  title,
  props,
}: {
  ready: ComponentType<WidgetProps> | undefined;
  load: PanelLoader<WidgetProps>;
  title: string;
  props: WidgetProps;
}) {
  const [Ready] = useState(() => ready);
  if (Ready) return <Ready {...props} />;
  return <DeferredPanel label={title} load={load} panelProps={props} />;
}

// Allows preloading a known custom layout before synchronous rendering.
export async function preloadWidgets(ids: Iterable<string> = loaders.keys()) {
  await Promise.all(Array.from(ids, (id) => loaders.get(id)?.()));
}
