using System.Globalization;
using System.Text;

namespace Mockly.Driver.Internal;

/// <summary>Writes strings as YAML double-quoted scalars for the configs the driver generates.</summary>
internal static class YamlScalar
{
    /// <summary>
    /// <paramref name="s"/> as a YAML double-quoted scalar: <c>\</c> and <c>"</c> escaped, a line
    /// break, tab or other C0/C1 control character (and DEL, NEL, the line and paragraph
    /// separators, a BOM) written as an escape mockly's YAML parser accepts and never folds, and
    /// everything else — characters outside the Basic Multilingual Plane such as emoji included —
    /// written as is. (A JSON encoder would write those as a <c>🎉</c> surrogate pair,
    /// which YAML does not accept.)
    /// </summary>
    internal static string Quote(string s)
    {
        var sb = new StringBuilder(s.Length + 2).Append('"');
        foreach (var c in s)
        {
            switch (c)
            {
                case '\\': sb.Append("\\\\"); break;
                case '"': sb.Append("\\\""); break;
                case '\n': sb.Append("\\n"); break;
                case '\r': sb.Append("\\r"); break;
                case '\t': sb.Append("\\t"); break;
                default:
                    if (c < 0x20 || (c >= 0x7F && c <= 0x9F) || c == 0x2028 || c == 0x2029 || c == 0xFEFF)
                        sb.Append("\\u").Append(((int)c).ToString("x4", CultureInfo.InvariantCulture));
                    else
                        sb.Append(c); // a surrogate pair stays a pair: written as one UTF-8 character
                    break;
            }
        }
        return sb.Append('"').ToString();
    }
}
