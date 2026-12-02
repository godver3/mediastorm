import { MAX_PADDING_SECONDS } from '@/api/recordings';

export const toMin = (s: number | undefined) => Math.round((s ?? 0) / 60);
export const MAX_PADDING_MIN = MAX_PADDING_SECONDS / 60;

export function MinutesField({
  label,
  value,
  onChange,
  disabled,
  hint,
}: {
  label: string;
  value: number;
  onChange: (v: number) => void;
  disabled?: boolean;
  hint?: string;
}) {
  return (
    <label className="flex flex-col gap-1 text-sm">
      <span className="text-muted">{label}</span>
      <span className="flex items-center gap-2">
        <input
          type="number"
          min={0}
          max={MAX_PADDING_MIN}
          value={value}
          disabled={disabled}
          onChange={(e) =>
            onChange(
              Math.min(MAX_PADDING_MIN, Math.max(0, Math.round(Number(e.target.value) || 0))),
            )
          }
          className="h-10 w-24 rounded-xl border border-line bg-surface px-3 focus:border-accent focus:outline-none disabled:opacity-50"
        />
        <span className="text-faint">min</span>
      </span>
      {hint && <span className="text-xs text-faint">{hint}</span>}
    </label>
  );
}
