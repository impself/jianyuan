/** 一次正在输入的 @ 引用：起点是 @ 的位置，query 是它后面的字符。 */
export interface Mention {
  start: number;
  query: string;
}

/**
 * mentionQuery 找出光标前正在输入的 @ 引用。
 * 遇到空格或新的 @ 就认为引用已经结束，这样中文提问里夹带的 @ 不会误触发选择器。
 */
export function mentionQuery(text: string, caret: number): Mention | null {
  const before = text.slice(0, caret);
  const start = before.lastIndexOf("@");
  if (start < 0) {
    return null;
  }
  const query = before.slice(start + 1);
  if (/[\s@]/.test(query)) {
    return null;
  }
  return { start, query };
}
