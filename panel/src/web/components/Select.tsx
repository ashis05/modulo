import { IconCheck, IconChevronDown } from "@tabler/icons-react";
import { Select as S } from "radix-ui";
import { ico } from "./ui";

export type Option = { value: string; label: string; disabled?: boolean };

export function Select({
  value,
  onValueChange,
  options,
  label,
  disabled,
  placeholder,
}: {
  value: string;
  onValueChange: (v: string) => void;
  options: Option[];
  label: string;
  disabled?: boolean;
  placeholder?: string;
}) {
  return (
    <S.Root value={value} onValueChange={onValueChange} disabled={disabled}>
      <S.Trigger className="input select" aria-label={label}>
        <S.Value placeholder={placeholder} />
        <S.Icon asChild>
          <IconChevronDown {...ico} />
        </S.Icon>
      </S.Trigger>
      <S.Portal>
        <S.Content
          className="menu pop"
          position="popper"
          sideOffset={6}
          style={{ minWidth: "var(--radix-select-trigger-width)" }}
        >
          <S.Viewport>
            {options.map((o) => (
              <S.Item key={o.value} value={o.value} disabled={o.disabled} className="mi">
                <S.ItemText>{o.label}</S.ItemText>
                <S.ItemIndicator className="r">
                  <IconCheck {...ico} />
                </S.ItemIndicator>
              </S.Item>
            ))}
          </S.Viewport>
        </S.Content>
      </S.Portal>
    </S.Root>
  );
}
