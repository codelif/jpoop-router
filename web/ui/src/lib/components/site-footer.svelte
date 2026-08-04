<script>
  /**
   * The one piece of branding either page carries.
   *
   * Deliberately at the bottom and deliberately small. The file browser has no
   * title, no logo and no wordmark in its header, because the header is where
   * someone is trying to read a folder path on a 390 px screen and a brand
   * there costs them the thing they came for. A quiet line under the content
   * says who made it without ever being in the way.
   *
   * Matches the other JPoop projects: one centred line, a hairline above it,
   * muted at the size of a caption.
   */
  const REPO = 'https://github.com/codelif/jpoop-router';
  const HOME = 'https://jpoop.in';
</script>

<footer class="border-t">
  <div
    class="text-ink-faint mx-auto flex flex-wrap items-center justify-center gap-x-2 gap-y-1
           px-4 py-3.5 text-center text-[11px]"
  >
    <span>
      Made with <span aria-hidden="true">💩</span><span class="sr-only">love</span> by
      <!-- New tab, because leaving takes the visitor out of a folder they may
           be several levels into and the back button does not always bring the
           listing back the way they left it. -->
      <a
        class="hover:text-ink underline-offset-2 transition-colors hover:underline"
        href={HOME}
        target="_blank"
        rel="noopener noreferrer"
      >
        JPoop™
      </a>
    </span>
    <span aria-hidden="true" class="text-etch">·</span>
    <a
      class="hover:text-ink underline-offset-2 transition-colors hover:underline"
      href={REPO}
      target="_blank"
      rel="noopener noreferrer"
    >
      Source
    </a>
  </div>
</footer>
