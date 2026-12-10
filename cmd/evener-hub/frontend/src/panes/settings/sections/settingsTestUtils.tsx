// One render harness for the settings-section tests: the section under test
// beside the app's toast surface, so a test that fires a toast can assert
// what the user actually sees.
import { render } from "@testing-library/react";
import type { ReactNode } from "react";
import { Toast } from "../../../widgets";

export function renderWithToasts(children: ReactNode): void {
  render(
    <>
      {children}
      <Toast />
    </>,
  );
}
