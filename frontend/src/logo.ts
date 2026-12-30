// The Pentaflake mark: five pentagons touching at single corners.
const PENTAGON = 'M0 -38.2L36.33 -11.8L22.45 30.9L-22.45 30.9L-36.33 -11.8Z';
const CENTRES = [[0, -61.8], [58.78, -19.1], [36.33, 50], [-36.33, 50], [-58.78, -19.1]];
const GOLD = '#C9A227';

export function markSvg(size: number, style: 'solid' | 'outline'): string {
  const paint = style === 'solid'
    ? `fill="${GOLD}"`
    : `fill="none" stroke="${GOLD}" stroke-width="3" stroke-linejoin="round"`;
  const paths = CENTRES.map(([x, y]) => `<path d="${PENTAGON}" transform="translate(${x} ${y})"/>`).join('');
  return `<svg width="${size}" height="${size}" viewBox="-100 -109.55 200 200" aria-hidden="true" `
    + `xmlns="http://www.w3.org/2000/svg" ${paint}>${paths}</svg>`;
}
