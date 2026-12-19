import { expect, test } from "bun:test";
import { parseProxyList, proxiesView } from "./ClientIpProxiesCard.tsx";

test("the proxy list splits on lines, spaces and commas and drops blanks", () => {
  expect(parseProxyList(" 10.42.5.0/24\n\nfd00::/64, 192.0.2.0/28 ")).toEqual([
    "10.42.5.0/24",
    "fd00::/64",
    "192.0.2.0/28",
  ]);
  expect(parseProxyList("  \n ")).toEqual([]);
});

test("a response without a list reads as an empty, unpreset list", () => {
  expect(proxiesView({})).toEqual({ cidrs: [], preset: false });
  expect(proxiesView({ cidrs: ["10.0.0.0/8"], preset: true })).toEqual({
    cidrs: ["10.0.0.0/8"],
    preset: true,
  });
});
