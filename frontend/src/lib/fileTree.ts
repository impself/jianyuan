export interface FileNode {
  name: string;
  path: string;
  isDirectory: boolean;
}

export type DirectoryListing =
  | { status: "loading" }
  | { status: "error"; message: string }
  | { status: "ready"; entries: FileNode[] };

/** basename 取路径的最后一段，用作标签页标题。 */
export function basename(path: string): string {
  return path.slice(path.lastIndexOf("/") + 1);
}

function isEntry(value: unknown): value is { name: string; is_dir: boolean } {
  return typeof value === "object" && value !== null && "name" in value &&
    typeof value.name === "string" && value.name !== "" && value.name !== "." && value.name !== ".." &&
    !/[\\/]/.test(value.name) && "is_dir" in value && typeof value.is_dir === "boolean";
}

export function directoryNodes(parent: string, response: unknown): FileNode[] {
  if (!Array.isArray(response) || !response.every(isEntry)) {
    throw new Error("后端返回了无效的目录条目");
  }
  return response.map(({ name, is_dir }) => ({
    name,
    path: parent === "." ? name : parent + "/" + name,
    isDirectory: is_dir,
  })).sort((a, b) => a.isDirectory === b.isDirectory ? a.name.localeCompare(b.name) : a.isDirectory ? -1 : 1);
}
