<script>
  /**
   * The glyph beside a row.
   *
   * Eight icons rather than one, because in a folder of forty files the shape
   * on the left is how you find the video among the slide decks without reading
   * a single name. Eight and no more: every distinct glyph is bytes on a
   * metered link, and past this the distinctions stop paying for themselves.
   *
   * Every import here is a static specifier, so Rollup can see the whole set
   * and tree-shake the rest of the icon package. A dynamic map keyed by
   * extension would pull the entire library into the bundle.
   */
  import FolderIcon from '@lucide/svelte/icons/folder';
  import LockIcon from '@lucide/svelte/icons/lock';
  import FileIcon from '@lucide/svelte/icons/file';
  import DocIcon from '@lucide/svelte/icons/file-text';
  import ImageIcon from '@lucide/svelte/icons/file-image';
  import VideoIcon from '@lucide/svelte/icons/file-video';
  import AudioIcon from '@lucide/svelte/icons/file-audio';
  import ArchiveIcon from '@lucide/svelte/icons/file-archive';
  import SheetIcon from '@lucide/svelte/icons/file-spreadsheet';
  import CodeIcon from '@lucide/svelte/icons/file-code';

  let { name = '', dir = false, denied = false, class: className = 'size-4' } = $props();

  // Grouped by what someone is looking for, not by format family: a .doc and a
  // .pdf are both "something to read", and separating them would buy nothing.
  const KINDS = [
    [DocIcon, ['pdf', 'doc', 'docx', 'odt', 'rtf', 'txt', 'md', 'tex']],
    [ImageIcon, ['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'bmp', 'heic', 'avif']],
    [VideoIcon, ['mp4', 'mkv', 'avi', 'mov', 'webm', 'wmv', 'flv', 'm4v']],
    [AudioIcon, ['mp3', 'wav', 'flac', 'm4a', 'aac', 'ogg', 'opus']],
    [ArchiveIcon, ['zip', 'rar', '7z', 'tar', 'gz', 'bz2', 'xz', 'iso']],
    [SheetIcon, ['xls', 'xlsx', 'csv', 'ods', 'tsv']],
    [CodeIcon, ['c', 'h', 'cpp', 'py', 'js', 'ts', 'java', 'go', 'rs', 'sh', 'json', 'xml', 'html', 'css', 'sql']],
  ];

  const EXTENSIONS = new Map();
  for (const [icon, list] of KINDS) {
    for (const extension of list) EXTENSIONS.set(extension, icon);
  }

  const Glyph = $derived.by(() => {
    if (denied) return LockIcon;
    if (dir) return FolderIcon;
    const dot = name.lastIndexOf('.');
    if (dot < 1) return FileIcon;
    return EXTENSIONS.get(name.slice(dot + 1).toLowerCase()) ?? FileIcon;
  });

  // Amber is the palette's one meaning — this is not yours — so it is spent
  // here and on nothing else in the listing. Folders take the teal that means
  // "a way through"; files stay unlit so the folders lead the eye.
  const tone = $derived(
    denied ? 'text-exposed' : dir ? 'text-protected' : 'text-ink-faint',
  );
</script>

<Glyph class="{tone} {className} shrink-0" aria-hidden="true" />
