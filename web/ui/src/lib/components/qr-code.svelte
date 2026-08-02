<script>
  import { encode } from 'uqr';

  /**
   * Renders a QR code as SVG rectangles.
   *
   * Rectangles rather than a generated SVG string dropped in with {@html}:
   * that would be innerHTML on a live element, which this console's CSP
   * blocks, and it would also mean trusting a string to be markup-safe when it
   * does not have to be trusted at all.
   *
   * Encoded in the browser, so the enrolment secret is never turned into an
   * image by anything but the page the operator is already looking at.
   */
  let { value, size = 200, label = 'QR code' } = $props();

  const matrix = $derived(encode(value, { ecc: 'M' }));
  const quiet = 2;
  const extent = $derived(matrix.size + quiet * 2);
</script>

<svg
  viewBox="0 0 {extent} {extent}"
  width={size}
  height={size}
  role="img"
  aria-label={label}
  shape-rendering="crispEdges"
>
  <rect width={extent} height={extent} fill="#fff" />
  {#each matrix.data as row, y (y)}
    {#each row as filled, x (x)}
      {#if filled}
        <rect x={x + quiet} y={y + quiet} width="1" height="1" fill="#000" />
      {/if}
    {/each}
  {/each}
</svg>
