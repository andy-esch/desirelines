import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import ChartTooltipRow from "./ChartTooltipRow";

const markOf = (container: HTMLElement) =>
  container.querySelector<HTMLElement>('[aria-hidden="true"]');

describe("ChartTooltipRow", () => {
  it("shows a label and its value, without a mark unless given one", () => {
    const { container } = render(<ChartTooltipRow label="Volume" value="42 mi" />);

    expect(screen.getByText("Volume")).toBeInTheDocument();
    expect(screen.getByText("42 mi")).toBeInTheDocument();
    expect(markOf(container)).toBeNull();
  });

  // Read the inline styles as written: jsdom can't match custom properties in toHaveStyle.
  it("gives a sport mark the theme's sport shape and outline", () => {
    const { container } = render(
      <ChartTooltipRow label="Running" value="6h" mark={{ kind: "sport", color: "red" }} />
    );

    const mark = markOf(container)!;
    expect(mark.style.backgroundColor).toBe("red");
    expect(mark.style.borderRadius).toContain("--sport-mark-radius");
    expect(mark.style.boxShadow).toContain("--color-chart-mark-outline");
  });

  it("gives a line mark the theme's corner and no outline", () => {
    const { container } = render(
      <ChartTooltipRow label="Actual" value="2,450" mark={{ kind: "line", color: "red" }} />
    );

    const mark = markOf(container)!;
    expect(mark.style.borderRadius).toContain("--radius");
    expect(mark.style.boxShadow).toBe("");
  });
});
