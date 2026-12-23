import { useEffect } from "react";
import { PRODUCT } from "./brand";

export function useTitle(title: string) {
  useEffect(() => {
    document.title = `${title} · ${PRODUCT}`;
  }, [title]);
}
