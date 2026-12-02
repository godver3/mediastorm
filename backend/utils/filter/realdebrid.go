package filter

// RealDebridRestrictedReleaseTerm reflects the filename rules as of the
// 2026-10-14 retest: https://debridmediamanager.com/rd-filename-filters.html.
// RD refuses a name containing any of eleven substrings, anywhere in the name,
// with the separator matching exactly:
//   - WEB-DL, WEB.x264 and WEB.H264 only in that exact capitalization
//     (web-dl, WEB.h264, WEB.X264 pass);
//   - WEBRip, BDRip, HDRip, DVDRip, HDTV.x264, HDTV.XviD, BluRay.x264 and
//     p.BluRay.DTS (a resolution right before BluRay.DTS) in any capitalization.
//
// CompileTerms prefixes regex terms with (?i), so the WEB group turns it off
// locally and the rest stays case-insensitive.
const RealDebridRestrictedReleaseTerm = `/(?-i:WEB-DL|WEB\.x264|WEB\.H264)|WEBRip|BDRip|HDRip|DVDRip|HDTV\.x264|HDTV\.XviD|BluRay\.x264|p\.BluRay\.DTS/`
