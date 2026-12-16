"use client";

import { format, parse } from "date-fns";
import { CalendarIcon } from "lucide-react";
import type { DateRange } from "react-day-picker";

import { Button } from "@/components/ui/button";
import { Calendar } from "@/components/ui/calendar";
import { Field } from "@/components/ui/field";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { cn } from "@/lib/utils";

type DateRangeFilterProps = {
  startDate: string;
  endDate: string;
  onChange: (startDate: string, endDate: string) => void;
  placeholder?: string;
  className?: string;
  triggerClassName?: string;
};

export function DateRangeFilter({
  startDate,
  endDate,
  onChange,
  placeholder = "选择日期范围",
  className,
  triggerClassName,
}: DateRangeFilterProps) {
  const selected: DateRange | undefined = startDate
    ? {
        from: parse(startDate, "yyyy-MM-dd", new Date()),
        to: endDate ? parse(endDate, "yyyy-MM-dd", new Date()) : undefined,
      }
    : undefined;

  const label = startDate ? `${startDate} 至 ${endDate || startDate}` : placeholder;

  return (
    <Field className={cn("w-[240px]", className)}>
      <Popover>
        <PopoverTrigger asChild>
          <Button
            variant="outline"
            aria-label={startDate ? `${placeholder}：${label}` : placeholder}
            className={cn("h-10 justify-start rounded-xl border-stone-200 bg-white px-3 font-normal text-stone-700", triggerClassName)}
          >
            <CalendarIcon className="size-4 text-stone-400" />
            {label}
          </Button>
        </PopoverTrigger>
        <PopoverContent className="w-auto p-3" align="start">
          <Calendar
            mode="range"
            defaultMonth={selected?.from}
            selected={selected}
            onSelect={(value) => onChange(value?.from ? format(value.from, "yyyy-MM-dd") : "", value?.to ? format(value.to, "yyyy-MM-dd") : "")}
            numberOfMonths={2}
          />
        </PopoverContent>
      </Popover>
    </Field>
  );
}
