// The changed files as a tree of folders, single-folder chains collapsed
// ("app/src/gen"): what a folder's or a file's path names, for the picks
// and the menus that act on either.

import type { DirGroup, GitFile, TreeItem } from "./types.js";

export interface GitTreeItem extends Omit<TreeItem, "count" | "children"> {
  children: GitTreeItem[];
  count?: number;
}

interface TreeBuildNode {
  item: GitTreeItem | null;
  kids: Map<string, TreeBuildNode & { item: GitTreeItem }>;
}

export function buildGitTree(files: readonly GitFile[] | null | undefined): GitTreeItem[] {
  const root: TreeBuildNode = { item: null, kids: new Map() };
  for (const f of files || []) {
    const path = String(f.path || "");
    if (!path) continue;
    const parts = path.split("/");
    let cur: TreeBuildNode = root;
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      let next = cur.kids.get(part);
      if (!next) {
        next = {
          item: {
            key: parts.slice(0, i + 1).join("/"),
            name: part,
            dir: i < parts.length - 1,
            added: 0,
            removed: 0,
            file: null,
            children: [],
          },
          kids: new Map(),
        };
        cur.kids.set(part, next);
      }
      next.item.added += Number(f.added) || 0;
      next.item.removed += Number(f.removed) || 0;
      if (i === parts.length - 1) {
        next.item.file = f;
      }
      cur = next;
    }
  }

  function build(node: TreeBuildNode): GitTreeItem[] {
    const out: GitTreeItem[] = [];
    for (const child of node.kids.values()) {
      const it: GitTreeItem = { ...child.item, children: build(child) };
      while (it.dir && it.children.length === 1 && it.children[0].dir) {
        const only = it.children[0];
        it.key = only.key;
        it.name = `${it.name}/${only.name}`;
        it.children = only.children;
      }
      out.push(it);
    }
    out.sort((a, b) => {
      if (a.dir !== b.dir) return a.dir ? -1 : 1;
      const al = a.name.toLowerCase();
      const bl = b.name.toLowerCase();
      if (al < bl) return -1;
      if (al > bl) return 1;
      return 0;
    });
    return out;
  }

  return build(root);
}

export function findTreeItem(items: readonly GitTreeItem[] | null | undefined, key: string): GitTreeItem | null {
  for (const it of items || []) {
    if (it.key === key) return it;
    if (it.dir && it.children && it.children.length > 0) {
      const found = findTreeItem(it.children, key);
      if (found) return found;
    }
  }
  return null;
}

export function itemPaths(item: GitTreeItem | null | undefined, out: string[] = []): string[] {
  if (!item) return out;
  if (!item.dir) {
    if (item.file && item.file.path) out.push(item.file.path);
    return out;
  }
  for (const c of item.children || []) {
    itemPaths(c, out);
  }
  return out;
}

export function itemFiles(item: GitTreeItem | null | undefined, out: GitFile[] = []): GitFile[] {
  if (!item) return out;
  if (!item.dir) {
    if (item.file) out.push(item.file);
    return out;
  }
  for (const c of item.children || []) {
    itemFiles(c, out);
  }
  return out;
}

// dirGroups gathers changed files by their direct parent folder, folders in
// path order and the files in each by path: what the changes list shows, one
// heading per folder.
export function dirGroups(files: readonly GitFile[] | null | undefined): DirGroup[] {
  const byDir = new Map<string, DirGroup>();
  for (const f of files || []) {
    const path = String(f.path || "");
    if (!path) continue;
    const slash = path.lastIndexOf("/");
    const dir = slash >= 0 ? path.slice(0, slash) : "";
    let g = byDir.get(dir);
    if (!g) {
      g = { dir, files: [], added: 0, removed: 0 };
      byDir.set(dir, g);
    }
    g.files.push(f);
    g.added += Number(f.added) || 0;
    g.removed += Number(f.removed) || 0;
  }
  const groups = Array.from(byDir.values());
  // The repository's own files come after its folders'.
  groups.sort((a, b) => (a.dir === "" ? 1 : b.dir === "" ? -1 : a.dir < b.dir ? -1 : a.dir > b.dir ? 1 : 0));
  for (const g of groups) {
    g.files.sort((a, b) => {
      const ap = a.path || "";
      const bp = b.path || "";
      return ap < bp ? -1 : ap > bp ? 1 : 0;
    });
  }
  return groups;
}
