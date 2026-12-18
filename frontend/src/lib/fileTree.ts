export interface FileNode {
  name: string;
  path: string;
  isFile: boolean;
  children: FileNode[];
}

/** basename 取路径的最后一段，用作标签页标题。 */
export function basename(path: string): string {
  return path.slice(path.lastIndexOf("/") + 1);
}

function sortNodes(nodes: FileNode[]): FileNode[] {
  nodes.sort((a, b) => (a.isFile === b.isFile ? a.name.localeCompare(b.name) : a.isFile ? 1 : -1));
  for (const node of nodes) {
    sortNodes(node.children);
  }
  return nodes;
}

/** buildTree 把后端给的扁平相对路径拼成目录树；路径里的每一段都是清单里的真实条目。 */
export function buildTree(files: readonly string[]): FileNode[] {
  const root: FileNode = { name: "", path: "", isFile: false, children: [] };
  for (const file of files) {
    let level = root;
    let path = "";
    const segments = file.split("/");
    for (const [index, name] of segments.entries()) {
      path = path === "" ? name : path + "/" + name;
      const isFile = index === segments.length - 1;
      let node = level.children.find((child) => child.name === name && child.isFile === isFile);
      if (node === undefined) {
        node = { name, path, isFile, children: [] };
        level.children.push(node);
      }
      level = node;
    }
  }
  return sortNodes(root.children);
}
