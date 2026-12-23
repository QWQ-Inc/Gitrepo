'use strict';

// The page that sends a GitHub App manifest to GitHub posts its form at
// once; without scripts its button does the same.
document.addEventListener('DOMContentLoaded', function () {
  var form = document.getElementById('manifest-form');
  if (form) form.submit();
});
