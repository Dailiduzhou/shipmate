import { NextResponse } from "next/server";

export async function GET() {
  const ready = checkDatabase() ? "ok" : "unavailable";
  return NextResponse.json({ status: ready });
}

function checkDatabase() {
  return Boolean(process.env.DATABASE_URL);
}
